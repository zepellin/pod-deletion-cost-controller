package controller

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"

	"github.com/zepellin/pod-deletion-cost-controller/internal/config"
	"github.com/zepellin/pod-deletion-cost-controller/internal/metrics"
	"github.com/zepellin/pod-deletion-cost-controller/internal/strategy"
	"github.com/zepellin/pod-deletion-cost-controller/internal/telemetry"
)

const annotationDeletionCost = "controller.kubernetes.io/pod-deletion-cost"

// labelTaskState mirrors the deletion-cost decision as a label, so it can be
// used in a label selector — e.g. a PodDisruptionBudget with minAvailable:
// 100% scoped to idle pods, to keep voluntary disruptions (node drains,
// cluster-autoscaler/Karpenter consolidation) from taking down more idle
// capacity than the workload can currently spare.
const labelTaskState = "pdcc/task-state"

const (
	taskStateBusy = "busy"
	taskStateIdle = "idle"
)

// taskState collapses a strategy decision's cost class into the two-state
// label value. ClassNoMetrics folds into busy: metrics not being available yet
// means the pod is still starting, not that it has finished its work, so it
// gets the same protection posture as an actively busy pod.
func taskState(class string) string {
	if class == strategy.ClassIdle {
		return taskStateIdle
	}
	return taskStateBusy
}

// patchBackoff is used when the API server signals it is overloaded (429 / 503 / timeout).
// Five attempts: ~200 ms → 400 ms → 800 ms → 1.6 s → 3.2 s, capped at 8 s.
var patchBackoff = wait.Backoff{
	Duration: 200 * time.Millisecond,
	Factor:   2.0,
	Jitter:   0.1,
	Steps:    5,
	Cap:      8 * time.Second,
}

func isRetryablePatchErr(err error) bool {
	return kerrors.IsTooManyRequests(err) ||
		kerrors.IsServerTimeout(err) ||
		kerrors.IsServiceUnavailable(err)
}

// syncStats accumulates per-sync telemetry across all targets.
type syncStats struct {
	// pods maps namespace → cost_class → pod count for the current cycle.
	pods   map[string]map[string]int
	errors bool
}

func (s *syncStats) recordPod(namespace, costClass string) {
	if s.pods[namespace] == nil {
		s.pods[namespace] = make(map[string]int)
	}
	s.pods[namespace][costClass]++
}

// Syncer periodically reconciles pod-deletion-cost annotations for all configured targets.
type Syncer struct {
	k8s        kubernetes.Interface
	metrics    metrics.Getter
	cfg        *config.Config
	log        *slog.Logger
	strategies []strategy.Strategy
	rec        *telemetry.Recorder
}

func New(k8s kubernetes.Interface, mc metrics.Getter, cfg *config.Config, log *slog.Logger, rec *telemetry.Recorder) (*Syncer, error) {
	strategies := make([]strategy.Strategy, len(cfg.Targets))
	for i, t := range cfg.Targets {
		strat, err := strategy.New(t.Strategy, cfg.StrategyParams(t))
		if err != nil {
			return nil, fmt.Errorf("target %s/%s: %w", t.Namespace, t.LabelSelector, err)
		}
		strategies[i] = strat
	}
	return &Syncer{k8s: k8s, metrics: mc, cfg: cfg, log: log, strategies: strategies, rec: rec}, nil
}

// Run blocks, syncing on every tick, until ctx is cancelled.
func (s *Syncer) Run(ctx context.Context) error {
	s.log.Info("syncer started", "interval", s.cfg.SyncInterval, "targets", len(s.cfg.Targets))

	s.SyncOnce(ctx)

	ticker := time.NewTicker(s.cfg.SyncInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			s.SyncOnce(ctx)
		}
	}
}

// SyncOnce runs a single reconciliation pass across all targets. Run calls it
// on every tick; tests call it directly.
func (s *Syncer) SyncOnce(ctx context.Context) {
	start := time.Now()
	stats := &syncStats{pods: make(map[string]map[string]int)}

	for i, target := range s.cfg.Targets {
		if err := s.syncTarget(ctx, target, s.strategies[i], stats); err != nil {
			if ctx.Err() != nil {
				// Shutting down or no longer the leader. That is not a failure, and the
				// cycle did not complete, so it is not recorded as one either.
				s.log.Info("sync interrupted", "cause", context.Cause(ctx))
				return
			}
			stats.errors = true
			s.log.Error("target sync failed",
				"namespace", target.Namespace,
				"selector", target.LabelSelector,
				"err", err)
		}
	}

	// Rebuild the pods_managed gauge from scratch each cycle so removed targets
	// or pods don't leave stale label sets behind.
	s.rec.ResetPodsManaged()
	for ns, classes := range stats.pods {
		for class, count := range classes {
			s.rec.SetPodsManaged(ns, class, float64(count))
		}
	}
	s.rec.ObserveSyncCycle(time.Since(start), stats.errors)
}

func (s *Syncer) syncTarget(ctx context.Context, t config.Target, strat strategy.Strategy, stats *syncStats) error {
	pods, err := s.k8s.CoreV1().Pods(t.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: t.LabelSelector,
		// Serve from the API server's watch cache instead of doing a quorum read
		// from etcd. The result may lag by a fraction of a second, which is
		// harmless here: a stale annotation value only costs one redundant patch,
		// and the patch itself is idempotent.
		ResourceVersion: "0",
	})
	if err != nil {
		return fmt.Errorf("list pods: %w", err)
	}

	usage := s.readCPU(ctx, t)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	live := make(map[types.UID]bool, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		live[pod.UID] = true
		if err := s.syncPod(ctx, pod, usage, strat, stats); err != nil {
			if ctx.Err() != nil {
				return err
			}
			stats.errors = true
			s.log.Error("pod sync failed",
				"pod", pod.Name,
				"namespace", pod.Namespace,
				"err", err)
		}
	}

	// Release per-pod state for pods that have gone away. Only safe after a
	// successful list — on a list error we must not treat every pod as deleted.
	if p, ok := strat.(strategy.Pruner); ok {
		p.Prune(live)
	}
	return nil
}

// cpuReadings holds the CPU usage of a target's pods for one cycle.
type cpuReadings struct {
	byPod map[string]*resource.Quantity
	err   error // set if the metrics request failed, in which case byPod is empty
}

// forPod returns a pod's CPU usage. If it is unknown, cpu is nil and reason is the
// value to report it under in pdcc_metrics_unavailable_total.
func (r cpuReadings) forPod(name string) (cpu *resource.Quantity, reason string) {
	cpu, listed := r.byPod[name]
	switch {
	case cpu != nil:
		return cpu, ""
	case r.err != nil:
		return nil, "error"
	case listed:
		return nil, "no_container"
	default:
		// Typical right after a pod starts: metrics-server hasn't scraped it yet.
		return nil, "not_found"
	}
}

// readCPU fetches the CPU usage of all of a target's pods. A failure does not stop
// the sync, because pods without a reading still need protecting, so it is logged
// here, once per target rather than once per pod.
func (s *Syncer) readCPU(ctx context.Context, t config.Target) cpuReadings {
	log := s.log.With("namespace", t.Namespace, "selector", t.LabelSelector)

	byPod, err := s.metrics.ListPodCPU(ctx, t.Namespace, t.LabelSelector, t.Containers)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("metrics unavailable, protecting all pods of this target", "err", err)
		}
		return cpuReadings{err: err}
	}

	unmatched := 0
	for _, cpu := range byPod {
		if cpu == nil {
			unmatched++
		}
	}
	if unmatched > 0 {
		log.Warn("configured containers have no CPU metrics, protecting the affected pods",
			"containers", t.Containers, "pods", unmatched)
	}
	return cpuReadings{byPod: byPod}
}

func (s *Syncer) syncPod(ctx context.Context, pod *corev1.Pod, usage cpuReadings, strat strategy.Strategy, stats *syncStats) error {
	log := s.log.With("pod", pod.Name, "namespace", pod.Namespace)

	// Skip pods not in the Running phase — Pending/Succeeded/Failed/Unknown pods
	// are either not stable or done; don't interfere with their lifecycle.
	if pod.Status.Phase != corev1.PodRunning {
		log.Debug("skip: pod not running", "phase", pod.Status.Phase)
		return nil
	}

	// Skip pods already being terminated.
	if pod.DeletionTimestamp != nil {
		log.Debug("skip: pod terminating")
		return nil
	}

	d := s.decide(pod, usage, strat, log)
	stats.recordPod(pod.Namespace, d.Class)
	return s.reconcilePod(ctx, pod, d, log)
}

func (s *Syncer) decide(pod *corev1.Pod, usage cpuReadings, strat strategy.Strategy, log *slog.Logger) strategy.Decision {
	cpu, reason := usage.forPod(pod.Name)
	d := strat.Decide(pod.UID, cpu)
	if cpu == nil {
		s.rec.RecordMetricsUnavailable(pod.Namespace, reason)
		log.Debug("cost decided (no metrics)", "reason", reason, "cost", d.Cost, "class", d.Class)
		return d
	}
	log.Debug("cost decided", "cpu", cpu.String(), "cost", d.Cost, "class", d.Class)
	return d
}

func (s *Syncer) reconcilePod(ctx context.Context, pod *corev1.Pod, d strategy.Decision, log *slog.Logger) error {
	desiredCost := strconv.FormatInt(int64(d.Cost), 10)
	desiredState := taskState(d.Class)
	if pod.Annotations[annotationDeletionCost] == desiredCost && pod.Labels[labelTaskState] == desiredState {
		return nil
	}

	patch := fmt.Sprintf(
		`{"metadata":{"annotations":{%q:%q},"labels":{%q:%q}}}`,
		annotationDeletionCost, desiredCost, labelTaskState, desiredState,
	)

	var lastErr error
	err := wait.ExponentialBackoffWithContext(ctx, patchBackoff, func(ctx context.Context) (bool, error) {
		_, lastErr = s.k8s.CoreV1().Pods(pod.Namespace).Patch(
			ctx, pod.Name, types.MergePatchType, []byte(patch), metav1.PatchOptions{},
		)
		if lastErr == nil {
			return true, nil
		}
		if isRetryablePatchErr(lastErr) {
			log.Warn("patch throttled, retrying", "err", lastErr)
			return false, nil
		}
		return false, lastErr
	})
	// The pod was deleted between the list and the patch. Routine during
	// scale-down — exactly what this controller influences — so it is not an error.
	if kerrors.IsNotFound(lastErr) {
		s.rec.RecordAnnotationPatch(pod.Namespace, "gone")
		log.Debug("skip: pod deleted before patch")
		return nil
	}
	if err != nil {
		s.rec.RecordAnnotationPatch(pod.Namespace, "error")
		// wait.Interrupted covers both "retries exhausted" and "context cancelled".
		// lastErr is nil in the latter case if the context was already done before
		// the first attempt, so fall back to the error the wait loop returned.
		if wait.Interrupted(err) && lastErr != nil {
			return fmt.Errorf("patch annotation: retries exhausted: %w", lastErr)
		}
		return fmt.Errorf("patch annotation: %w", err)
	}

	s.rec.RecordAnnotationPatch(pod.Namespace, "updated")
	log.Info("pod state updated",
		"cost_from", pod.Annotations[annotationDeletionCost], "cost_to", desiredCost,
		"state_from", pod.Labels[labelTaskState], "state_to", desiredState)
	return nil
}
