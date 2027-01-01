package metrics

import (
	"context"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Getter is the interface the syncer uses to query pod CPU usage.
type Getter interface {
	// ListPodCPU returns the CPU usage of every pod in namespace that matches
	// labelSelector, keyed by pod name. Only the named containers are summed; if
	// containers is empty, all of them are (including native sidecars in k8s 1.29+).
	//
	// Pods the metrics API has no data for yet are absent from the result. A nil
	// quantity means the pod has metrics, but not for any of the named containers.
	// Neither case says the pod is idle.
	ListPodCPU(ctx context.Context, namespace, labelSelector string, containers []string) (map[string]*resource.Quantity, error)
}

// GetterFunc is a function that implements Getter, useful in tests.
type GetterFunc func(ctx context.Context, namespace, labelSelector string, containers []string) (map[string]*resource.Quantity, error)

func (f GetterFunc) ListPodCPU(ctx context.Context, namespace, labelSelector string, containers []string) (map[string]*resource.Quantity, error) {
	return f(ctx, namespace, labelSelector, containers)
}
