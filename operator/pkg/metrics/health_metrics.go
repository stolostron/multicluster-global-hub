/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
)

const (
	// MetricNameReady is 1 only when MGH phase is Running and Ready condition is True, 0 otherwise.
	MetricNameReady = "multicluster_global_hub_ready"
	// MetricNamePhase reports the current MGH lifecycle phase (1 for active phase, 0 for inactive known phases).
	MetricNamePhase = "multicluster_global_hub_phase"
	// MetricNameStatusCondition reports MGH status conditions (1=True, 0=False, -1=Unknown).
	MetricNameStatusCondition = "multicluster_global_hub_status_condition"
	// MetricNameComponentStatusCondition reports MGH component status conditions (1=True, 0=False, -1=Unknown).
	MetricNameComponentStatusCondition = "multicluster_global_hub_component_status_condition"

	// PhaseUnknown is the bounded fallback phase label for empty or unlisted MGH status phases.
	PhaseUnknown = "Unknown"

	conditionTypeReady = "Ready"
)

// KnownPhases defines the allowlisted MGH lifecycle phases emitted by multicluster_global_hub_phase.
var KnownPhases = []string{
	string(v1alpha4.GlobalHubRunning),
	string(v1alpha4.GlobalHubProgressing),
	string(v1alpha4.GlobalHubUninstalling),
	string(v1alpha4.GlobalHubError),
}

// AllowedConditionTypes defines the bounded allowlist of MGH status condition types
// emitted by multicluster_global_hub_status_condition.
var AllowedConditionTypes = map[string]struct{}{
	"Ready":               {},
	"Database":            {},
	"DataRetentionParsed": {},
	"ACMResourceReady":    {},
	"BackupLabelAdded":    {},
	"InventoryAvailable":  {},
	"Kafka":               {},
}

// AllowedComponentNames defines the bounded allowlist of MGH component names
// emitted by multicluster_global_hub_component_status_condition.
var AllowedComponentNames = map[string]struct{}{
	"kafka":                              {},
	"multicluster-global-hub-postgresql": {},
	"multicluster-global-hub-manager":    {},
	"multicluster-global-hub-agent":      {},
	"multicluster-global-hub-grafana":    {},
	"inventory-api":                      {},
	"spicedb-operator":                   {},
}

// AllowedComponentConditionTypes defines the bounded allowlist of component condition types
// emitted by multicluster_global_hub_component_status_condition.
var AllowedComponentConditionTypes = map[string]struct{}{
	"Available": {},
}

// DefaultHealthMetrics is registered on controller-runtime's metrics registry and
// starts inactive so non-leader replicas suppress custom health metrics until elected.
var DefaultHealthMetrics = NewHealthMetrics(ctrlmetrics.Registry)

type componentConditionKey struct {
	component string
	condition string
}

type mghSeriesState struct {
	phases     map[string]struct{}
	conditions map[string]struct{}
	components map[componentConditionKey]struct{}
}

// HealthMetrics manages the 4 operator-published MulticlusterGlobalHub health gauges
// with bounded label allowlists, stale-series cleanup, and leader-election gating.
//
// MGH is a singleton, so the gauges carry no namespace/name identity labels; Prometheus
// already attaches the scrape target's namespace. Only one MGH's series are tracked.
type HealthMetrics struct {
	mu     sync.Mutex
	active bool

	ready                    *prometheus.GaugeVec
	phase                    *prometheus.GaugeVec
	statusCondition          *prometheus.GaugeVec
	componentStatusCondition *prometheus.GaugeVec

	// tracked holds the series published by the last SyncMGH; nil when none are published.
	tracked *mghSeriesState
}

// NewHealthMetrics constructs the 4 MGH health gauges and registers them on reg if non-nil.
// The returned HealthMetrics starts inactive until SetActive(true) is called on the elected leader.
func NewHealthMetrics(reg prometheus.Registerer) *HealthMetrics {
	h := &HealthMetrics{
		ready: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: MetricNameReady,
				Help: "Indicates whether the MulticlusterGlobalHub instance is ready " +
					"(1 when phase is Running and Ready condition is True, 0 otherwise).",
			},
			// No labels, but a GaugeVec (not a Gauge) so Reset can remove the series.
			[]string{},
		),
		phase: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: MetricNamePhase,
				Help: "Current lifecycle phase of the MulticlusterGlobalHub instance " +
					"(1 for the active phase, 0 for inactive known phases).",
			},
			[]string{"phase"},
		),
		statusCondition: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: MetricNameStatusCondition,
				Help: "Status of a MulticlusterGlobalHub condition (1 = True, 0 = False, -1 = Unknown).",
			},
			[]string{"condition"},
		),
		componentStatusCondition: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: MetricNameComponentStatusCondition,
				Help: "Status of a MulticlusterGlobalHub component condition " +
					"(1 = True, 0 = False, -1 = Unknown).",
			},
			[]string{"component", "condition"},
		),
	}

	if reg != nil {
		reg.MustRegister(
			h.ready,
			h.phase,
			h.statusCondition,
			h.componentStatusCondition,
		)
	}

	return h
}

// SetActive toggles whether this instance publishes custom MGH health metrics.
// Transitioning to inactive immediately clears all published series to prevent
// deposed leaders or standby replicas from serving stale metrics.
func (h *HealthMetrics) SetActive(active bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.active = active
	if !active {
		h.resetLocked()
	}
}

// IsActive reports whether this instance is currently allowed to publish custom health metrics.
func (h *HealthMetrics) IsActive() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.active
}

// SyncMGH updates the 4 health gauges to reflect the given MGH CR's committed status
// and deletes any stale condition, component, or fallback phase series published by
// the previous sync.
func (h *HealthMetrics) SyncMGH(mgh *v1alpha4.MulticlusterGlobalHub) {
	if mgh == nil {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.active {
		return
	}

	prev := h.tracked

	// 1. multicluster_global_hub_ready
	readyVal := 0.0
	if mgh.Status.Phase == v1alpha4.GlobalHubRunning &&
		meta.IsStatusConditionTrue(mgh.Status.Conditions, conditionTypeReady) {
		readyVal = 1.0
	}
	h.ready.WithLabelValues().Set(readyVal)

	// 2. multicluster_global_hub_phase
	activePhase := normalizePhase(mgh.Status.Phase)
	nextPhases := make(map[string]struct{}, len(KnownPhases)+1)
	for _, known := range KnownPhases {
		val := 0.0
		if known == activePhase {
			val = 1.0
		}
		h.phase.WithLabelValues(known).Set(val)
		nextPhases[known] = struct{}{}
	}
	if activePhase == PhaseUnknown {
		h.phase.WithLabelValues(PhaseUnknown).Set(1.0)
		nextPhases[PhaseUnknown] = struct{}{}
	}
	if prev != nil {
		for oldPhase := range prev.phases {
			if _, ok := nextPhases[oldPhase]; !ok {
				h.phase.DeleteLabelValues(oldPhase)
			}
		}
	}

	// 3. multicluster_global_hub_status_condition
	// Missing conditions emit no series; previously emitted conditions that disappear are deleted.
	nextConditions := make(map[string]struct{}, len(mgh.Status.Conditions))
	for _, cond := range mgh.Status.Conditions {
		if _, allowed := AllowedConditionTypes[cond.Type]; !allowed {
			continue
		}
		h.statusCondition.WithLabelValues(cond.Type).
			Set(conditionStatusValue(cond.Status))
		nextConditions[cond.Type] = struct{}{}
	}
	if prev != nil {
		for oldCond := range prev.conditions {
			if _, ok := nextConditions[oldCond]; !ok {
				h.statusCondition.DeleteLabelValues(oldCond)
			}
		}
	}

	// 4. multicluster_global_hub_component_status_condition
	// Removed components have their stale series deleted.
	nextComponents := make(map[componentConditionKey]struct{}, len(mgh.Status.Components))
	for mapKey, comp := range mgh.Status.Components {
		compName := comp.Name
		if compName == "" {
			compName = mapKey
		}
		if _, allowed := AllowedComponentNames[compName]; !allowed {
			continue
		}
		if _, allowed := AllowedComponentConditionTypes[comp.Type]; !allowed {
			continue
		}
		ck := componentConditionKey{
			component: compName,
			condition: comp.Type,
		}
		h.componentStatusCondition.WithLabelValues(ck.component, ck.condition).
			Set(conditionStatusValue(comp.Status))
		nextComponents[ck] = struct{}{}
	}
	if prev != nil {
		for oldComp := range prev.components {
			if _, ok := nextComponents[oldComp]; !ok {
				h.componentStatusCondition.DeleteLabelValues(oldComp.component, oldComp.condition)
			}
		}
	}

	h.tracked = &mghSeriesState{
		phases:     nextPhases,
		conditions: nextConditions,
		components: nextComponents,
	}
}

// Reset deletes all published health metric series. Because MGH is a singleton and the
// series carry no identity labels, this is how a deleted MGH's series are removed.
func (h *HealthMetrics) Reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.resetLocked()
}

func (h *HealthMetrics) resetLocked() {
	h.ready.Reset()
	h.phase.Reset()
	h.statusCondition.Reset()
	h.componentStatusCondition.Reset()
	h.tracked = nil
}

func normalizePhase(phase v1alpha4.GlobalHubPhaseType) string {
	p := string(phase)
	for _, known := range KnownPhases {
		if p == known {
			return known
		}
	}
	return PhaseUnknown
}

func conditionStatusValue(status metav1.ConditionStatus) float64 {
	switch status {
	case metav1.ConditionTrue:
		return 1.0
	case metav1.ConditionFalse:
		return 0.0
	default:
		return -1.0
	}
}
