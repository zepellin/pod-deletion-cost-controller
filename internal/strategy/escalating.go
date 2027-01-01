package strategy

import (
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
)

// Escalating increments cost by Step each sync cycle a pod remains above the CPU threshold,
// up to Max. When the pod drops below threshold, cost resets to ResetCost.
//
// This gives long-running busy pods progressively stronger deletion protection than
// pods that only recently became busy — useful when restarting a job that has been
// processing for a long time is more costly than restarting one that just started.
//
// Per-pod counters are held in memory only: they are released by Prune once a pod
// disappears, and are lost entirely on restart or leader failover (an escalated
// pod starts again from Step on the next cycle).
type Escalating struct {
	CPUThreshold  resource.Quantity
	Step          int32
	Max           int32
	ResetCost     int32
	NoMetricsCost int32
	costs         map[types.UID]int32
}

func (e *Escalating) Decide(uid types.UID, cpu *resource.Quantity) Decision {
	return e.decide(uid, cpu, func() int64 { return int64(e.Step) })
}

// decide is the state machine shared by the escalating strategies, which differ
// only in the increment a busy cycle earns.
func (e *Escalating) decide(uid types.UID, cpu *resource.Quantity, increment func() int64) Decision {
	cost, escalated := e.costs[uid]

	if cpu == nil {
		// A missed scrape says nothing about the work in progress, so it must not
		// take away protection the pod has already built up.
		if escalated {
			return Decision{Cost: max(cost, e.NoMetricsCost), Class: ClassNoMetrics}
		}
		return Decision{Cost: e.NoMetricsCost, Class: ClassNoMetrics}
	}
	if cpu.Cmp(e.CPUThreshold) <= 0 {
		delete(e.costs, uid)
		return Decision{Cost: e.ResetCost, Class: ClassIdle}
	}

	if !escalated {
		// Escalate from the idle cost when it is positive. Starting from zero would
		// rank a freshly busy pod below an idle one.
		cost = max(e.ResetCost, 0)
	}
	// Add in int64: near the top of the int32 range the sum would wrap around to a
	// negative cost, making the longest-running pod the first to be deleted.
	next := int32(min(int64(cost)+increment(), int64(e.Max)))
	if e.costs == nil {
		e.costs = make(map[types.UID]int32)
	}
	e.costs[uid] = next
	return Decision{Cost: next, Class: ClassBusy}
}

// Prune drops counters for pods that are no longer present. Without this, a pod
// that is deleted while busy — the normal end state for job-style workloads —
// would leave its entry behind for the lifetime of the process.
func (e *Escalating) Prune(live map[types.UID]bool) {
	for uid := range e.costs {
		if !live[uid] {
			delete(e.costs, uid)
		}
	}
}
