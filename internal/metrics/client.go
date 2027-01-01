package metrics

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metricsclient "k8s.io/metrics/pkg/client/clientset/versioned"
)

// Client wraps the metrics-server API.
type Client struct {
	mc metricsclient.Interface
}

func New(mc metricsclient.Interface) *Client {
	return &Client{mc: mc}
}

// ListPodCPU implements Getter with a single request, which is how the HPA
// controller and `kubectl top pods` read pod metrics too. Fetching pods one by
// one would tie the length of a sync cycle to the client-side rate limit.
func (c *Client) ListPodCPU(ctx context.Context, namespace, labelSelector string, containers []string) (map[string]*resource.Quantity, error) {
	list, err := c.mc.MetricsV1beta1().PodMetricses(namespace).List(ctx, metav1.ListOptions{LabelSelector: labelSelector})
	if err != nil {
		return nil, fmt.Errorf("list pod metrics: %w", err)
	}
	usage := make(map[string]*resource.Quantity, len(list.Items))
	for i := range list.Items {
		usage[list.Items[i].Name] = sumCPU(&list.Items[i], containers)
	}
	return usage, nil
}

// sumCPU returns nil when none of the selected containers reported CPU usage.
// That is an unknown, not zero usage: reading it as zero would mark a working
// pod as idle because of a typo in the containers list.
func sumCPU(pm *metricsv1beta1.PodMetrics, containers []string) *resource.Quantity {
	include := make(map[string]bool, len(containers))
	for _, c := range containers {
		include[c] = true
	}

	var total *resource.Quantity
	for _, cm := range pm.Containers {
		if len(containers) > 0 && !include[cm.Name] {
			continue
		}
		if cpu, ok := cm.Usage[corev1.ResourceCPU]; ok {
			if total == nil {
				total = resource.NewMilliQuantity(0, resource.DecimalSI)
			}
			total.Add(cpu)
		}
	}
	return total
}
