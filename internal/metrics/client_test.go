package metrics

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metricsclient "k8s.io/metrics/pkg/client/clientset/versioned"
)

// newTestClient returns a Client talking to an API server stub, and the requests
// that stub has received.
func newTestClient(t *testing.T, status int, response any) (*Client, *[]string) {
	t.Helper()
	requests := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests = append(*requests, r.Method+" "+r.URL.String())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	mc, err := metricsclient.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatalf("create metrics client: %v", err)
	}
	return New(mc), requests
}

func TestListPodCPU(t *testing.T) {
	busy := makePodMetrics(map[string]string{"main": "900m", "sidecar": "50m"})
	busy.Name = "busy-pod"
	sidecarOnly := makePodMetrics(map[string]string{"sidecar": "50m"})
	sidecarOnly.Name = "sidecar-only-pod"
	client, requests := newTestClient(t, http.StatusOK, &metricsv1beta1.PodMetricsList{
		TypeMeta: metav1.TypeMeta{APIVersion: "metrics.k8s.io/v1beta1", Kind: "PodMetricsList"},
		Items:    []metricsv1beta1.PodMetrics{*busy, *sidecarOnly},
	})

	got, err := client.ListPodCPU(context.Background(), "jobs", "app=video", []string{"main"})
	if err != nil {
		t.Fatalf("ListPodCPU: %v", err)
	}

	want := []string{"GET /apis/metrics.k8s.io/v1beta1/namespaces/jobs/pods?labelSelector=app%3Dvideo"}
	if !reflect.DeepEqual(*requests, want) {
		t.Errorf("requests: got %v, want %v", *requests, want)
	}
	if len(got) != 2 {
		t.Fatalf("want an entry for each of the 2 pods, got %v", got)
	}
	if cpu := got["busy-pod"]; cpu == nil || cpu.MilliValue() != 900 {
		t.Errorf("busy-pod: got %v, want 900m", cpu)
	}
	if cpu, ok := got["sidecar-only-pod"]; !ok || cpu != nil {
		t.Errorf("sidecar-only-pod: got %v (listed: %v), want a nil entry", cpu, ok)
	}
}

// A cluster without a metrics API answers 404. That must not look like an empty
// but successful response, which would only mean that no pod has been scraped yet.
func TestListPodCPU_MetricsAPINotInstalled(t *testing.T) {
	client, _ := newTestClient(t, http.StatusNotFound, &metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
		Status:   metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound,
		Message: "the server could not find the requested resource",
	})

	if got, err := client.ListPodCPU(context.Background(), "jobs", "app=video", nil); err == nil {
		t.Errorf("want an error, got %v", got)
	}
}

func makePodMetrics(containers map[string]string) *metricsv1beta1.PodMetrics {
	pm := &metricsv1beta1.PodMetrics{ObjectMeta: metav1.ObjectMeta{Name: "test-pod"}}
	for name, cpu := range containers {
		pm.Containers = append(pm.Containers, metricsv1beta1.ContainerMetrics{
			Name:  name,
			Usage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)},
		})
	}
	return pm
}

func TestSumCPU_AllContainers(t *testing.T) {
	pm := makePodMetrics(map[string]string{
		"main":    "100m",
		"sidecar": "50m",
	})
	got := sumCPU(pm, nil)
	want := resource.MustParse("150m")
	if got.Cmp(want) != 0 {
		t.Errorf("sumCPU all containers: got %v, want %v", got.String(), want.String())
	}
}

func TestSumCPU_FilteredContainers(t *testing.T) {
	pm := makePodMetrics(map[string]string{
		"main":    "300m",
		"sidecar": "200m",
	})
	got := sumCPU(pm, []string{"main"})
	want := resource.MustParse("300m")
	if got.Cmp(want) != 0 {
		t.Errorf("sumCPU filtered: got %v, want %v", got.String(), want.String())
	}
}

func TestSumCPU_NoMatchingContainers(t *testing.T) {
	pm := makePodMetrics(map[string]string{
		"main": "500m",
	})
	if got := sumCPU(pm, []string{"nonexistent"}); got != nil {
		t.Errorf("sumCPU no match: got %v, want nil (unknown)", got.String())
	}
}

func TestSumCPU_EmptyContainers(t *testing.T) {
	pm := makePodMetrics(map[string]string{})
	if got := sumCPU(pm, nil); got != nil {
		t.Errorf("sumCPU empty pod: got %v, want nil (unknown)", got.String())
	}
}

func TestSumCPU_MultipleFilteredContainers(t *testing.T) {
	pm := makePodMetrics(map[string]string{
		"app":     "400m",
		"logger":  "100m",
		"sidecar": "50m",
	})
	got := sumCPU(pm, []string{"app", "logger"})
	want := resource.MustParse("500m")
	if got.Cmp(want) != 0 {
		t.Errorf("sumCPU multi-filter: got %v, want %v", got.String(), want.String())
	}
}
