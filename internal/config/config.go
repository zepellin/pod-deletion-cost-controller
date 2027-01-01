package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"go.yaml.in/yaml/v4"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/zepellin/pod-deletion-cost-controller/internal/strategy"
)

type raw struct {
	SyncInterval     string   `yaml:"syncInterval"`
	BusyCPUThreshold string   `yaml:"busyCPUThreshold"`
	BusyCost         int32    `yaml:"busyCost"`
	IdleCost         int32    `yaml:"idleCost"`
	NoMetricsCost    int32    `yaml:"noMetricsCost"`
	Targets          []Target `yaml:"targets"`
}

// Target specifies a set of pods to manage via label selector within a namespace.
type Target struct {
	Namespace     string `yaml:"namespace"`
	LabelSelector string `yaml:"labelSelector"`
	// Containers lists which container names to include when summing CPU.
	// Empty means all containers (including native sidecars) are summed.
	Containers []string `yaml:"containers"`
	// Strategy selects the costing algorithm: "threshold" (default), "escalating"
	// or "escalating-weighted".
	Strategy string `yaml:"strategy"`
	// EscalatingStep is the cost increment per busy sync cycle (escalating strategies only).
	// Under escalating-weighted it is the increment for a pod at escalatingCPUReference.
	// Defaults to busyCost/10 when zero.
	EscalatingStep int32 `yaml:"escalatingStep"`
	// EscalatingMax is the cost ceiling for the escalating strategies.
	// Defaults to 1000000 when zero.
	EscalatingMax int32 `yaml:"escalatingMax"`
	// EscalatingCPUReference is the CPU quantity that earns a full escalatingStep
	// per cycle under escalating-weighted. Defaults to "1000m" (one core) when empty.
	EscalatingCPUReference string `yaml:"escalatingCPUReference"`
}

// Config is the parsed, validated controller configuration.
type Config struct {
	SyncInterval     time.Duration
	BusyCPUThreshold resource.Quantity
	// BusyCost is the pod-deletion-cost annotation value for pods above the CPU threshold.
	BusyCost int32
	// IdleCost is the pod-deletion-cost annotation value for idle pods.
	IdleCost int32
	// NoMetricsCost is the cost assigned when metrics are unavailable (pod still starting).
	NoMetricsCost int32
	Targets       []Target
}

// StrategyParams translates the global settings plus one target's overrides
// into the inputs strategy.New expects. Defaulting of the escalating fields is
// left to the strategy package.
func (c *Config) StrategyParams(t Target) strategy.Params {
	p := strategy.Params{
		CPUThreshold:   c.BusyCPUThreshold,
		BusyCost:       c.BusyCost,
		IdleCost:       c.IdleCost,
		NoMetricsCost:  c.NoMetricsCost,
		EscalatingStep: t.EscalatingStep,
		EscalatingMax:  t.EscalatingMax,
	}
	// Unparseable or non-positive references are rejected by Load, so anything
	// that fails here can only be a hand-built Target: fall back to the default.
	if q, err := parseCPUReference(t); err == nil {
		p.EscalatingCPUReference = q
	}
	return p
}

// parseCPUReference parses a target's escalatingCPUReference. An empty value
// yields the zero quantity, which the strategy package reads as "use the default".
func parseCPUReference(t Target) (resource.Quantity, error) {
	if t.EscalatingCPUReference == "" {
		return resource.Quantity{}, nil
	}
	q, err := resource.ParseQuantity(t.EscalatingCPUReference)
	if err != nil {
		return resource.Quantity{}, fmt.Errorf("invalid escalatingCPUReference %q: %w", t.EscalatingCPUReference, err)
	}
	if q.MilliValue() <= 0 {
		return resource.Quantity{}, fmt.Errorf("escalatingCPUReference %q must be greater than zero", t.EscalatingCPUReference)
	}
	return q, nil
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}

	r := raw{
		SyncInterval:     "60s",
		BusyCPUThreshold: "500m",
		BusyCost:         10000,
		IdleCost:         0,
		NoMetricsCost:    10000,
	}
	// Reject unknown keys: a misspelled one would otherwise be dropped silently and
	// leave a default in force. An empty file (io.EOF) is valid and means defaults.
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parsing config: %w", err)
	}

	syncInterval, err := time.ParseDuration(r.SyncInterval)
	if err != nil {
		return nil, fmt.Errorf("invalid syncInterval %q: %w", r.SyncInterval, err)
	}
	if syncInterval <= 0 {
		return nil, fmt.Errorf("syncInterval %q must be greater than zero", r.SyncInterval)
	}

	threshold, err := resource.ParseQuantity(r.BusyCPUThreshold)
	if err != nil {
		return nil, fmt.Errorf("invalid busyCPUThreshold %q: %w", r.BusyCPUThreshold, err)
	}
	if threshold.Sign() < 0 {
		return nil, fmt.Errorf("busyCPUThreshold %q must not be negative", r.BusyCPUThreshold)
	}

	cfg := &Config{
		SyncInterval:     syncInterval,
		BusyCPUThreshold: threshold,
		BusyCost:         r.BusyCost,
		IdleCost:         r.IdleCost,
		NoMetricsCost:    r.NoMetricsCost,
		Targets:          r.Targets,
	}
	for _, t := range cfg.Targets {
		if err := cfg.validateTarget(t); err != nil {
			return nil, fmt.Errorf("target %s/%s: %w", t.Namespace, t.LabelSelector, err)
		}
	}
	return cfg, nil
}

func (c *Config) validateTarget(t Target) error {
	// To the API server an empty namespace means every namespace and an empty
	// selector means every pod, so leaving either out would annotate pods nobody
	// asked the controller to manage.
	if t.Namespace == "" {
		return errors.New("namespace is required")
	}
	selector, err := labels.Parse(t.LabelSelector)
	if err != nil {
		return fmt.Errorf("invalid labelSelector: %w", err)
	}
	if selector.Empty() {
		return errors.New("labelSelector is required")
	}
	if _, err := parseCPUReference(t); err != nil {
		return err
	}
	return strategy.Validate(t.Strategy, c.StrategyParams(t))
}
