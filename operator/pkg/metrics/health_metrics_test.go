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
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
)

func gatherMetricFamilies(t *testing.T, g prometheus.Gatherer) map[string]*dto.MetricFamily {
	t.Helper()
	families, err := g.Gather()
	require.NoError(t, err)
	result := make(map[string]*dto.MetricFamily, len(families))
	for _, mf := range families {
		result[mf.GetName()] = mf
	}
	return result
}

func gaugeValue(t *testing.T, g prometheus.Gatherer, metricName string, wantLabels map[string]string) (float64, bool) {
	t.Helper()
	families := gatherMetricFamilies(t, g)
	mf, ok := families[metricName]
	if !ok {
		return 0, false
	}
	for _, m := range mf.GetMetric() {
		if len(m.GetLabel()) != len(wantLabels) {
			continue
		}
		matched := true
		for _, lp := range m.GetLabel() {
			if wantLabels[lp.GetName()] != lp.GetValue() {
				matched = false
				break
			}
		}
		if matched {
			return m.GetGauge().GetValue(), true
		}
	}
	return 0, false
}

func totalSeriesCount(t *testing.T, g prometheus.Gatherer) int {
	t.Helper()
	families := gatherMetricFamilies(t, g)
	count := 0
	for _, name := range []string{
		MetricNameReady,
		MetricNamePhase,
		MetricNameStatusCondition,
		MetricNameComponentStatusCondition,
	} {
		if mf, ok := families[name]; ok {
			count += len(mf.GetMetric())
		}
	}
	return count
}

func healthyMGH(ns, name string) *v1alpha4.MulticlusterGlobalHub {
	return &v1alpha4.MulticlusterGlobalHub{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
		},
		Status: v1alpha4.MulticlusterGlobalHubStatus{
			Phase: v1alpha4.GlobalHubRunning,
			Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue},
				{Type: "Database", Status: metav1.ConditionTrue},
				{Type: "ACMResourceReady", Status: metav1.ConditionTrue},
			},
			Components: map[string]v1alpha4.StatusCondition{
				"multicluster-global-hub-manager": {
					Name:   "multicluster-global-hub-manager",
					Type:   "Available",
					Status: metav1.ConditionTrue,
				},
				"multicluster-global-hub-postgresql": {
					Name:   "multicluster-global-hub-postgresql",
					Type:   "Available",
					Status: metav1.ConditionTrue,
				},
				"kafka": {
					Name:   "kafka",
					Type:   "Available",
					Status: metav1.ConditionTrue,
				},
				"multicluster-global-hub-grafana": {
					Name:   "multicluster-global-hub-grafana",
					Type:   "Available",
					Status: metav1.ConditionTrue,
				},
			},
		},
	}
}

func TestHealthMetrics_ReadyCalculationAndPhaseTransitions(t *testing.T) {
	reg := prometheus.NewRegistry()
	hm := NewHealthMetrics(reg)
	hm.SetActive(true)

	ns, name := "multicluster-global-hub", "multiclusterglobalhub"
	base := map[string]string{}

	// 1. Healthy: Running + Ready=True -> ready=1, Running=1, others=0, 12 series total.
	mgh := healthyMGH(ns, name)
	hm.SyncMGH(mgh)

	v, ok := gaugeValue(t, reg, MetricNameReady, base)
	require.True(t, ok)
	assert.Equal(t, 1.0, v)

	for _, p := range KnownPhases {
		pv, ok := gaugeValue(t, reg, MetricNamePhase, map[string]string{"phase": p})
		require.True(t, ok, "expected phase series %s", p)
		if p == string(v1alpha4.GlobalHubRunning) {
			assert.Equal(t, 1.0, pv)
		} else {
			assert.Equal(t, 0.0, pv)
		}
	}
	assert.Equal(t, 12, totalSeriesCount(t, reg), "expected 1 ready + 4 phase + 3 condition + 4 component = 12 series")

	// 2. Running but Ready=False -> ready=0.
	mgh.Status.Conditions[0].Status = metav1.ConditionFalse
	hm.SyncMGH(mgh)
	v, ok = gaugeValue(t, reg, MetricNameReady, base)
	require.True(t, ok)
	assert.Equal(t, 0.0, v)

	// 3. Running but Ready condition missing -> ready=0.
	mgh.Status.Conditions = []metav1.Condition{{Type: "Database", Status: metav1.ConditionTrue}}
	hm.SyncMGH(mgh)
	v, ok = gaugeValue(t, reg, MetricNameReady, base)
	require.True(t, ok)
	assert.Equal(t, 0.0, v)

	// 4. Progressing even if Ready=True -> ready=0, Progressing=1, Running=0.
	mgh.Status.Phase = v1alpha4.GlobalHubProgressing
	mgh.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
	hm.SyncMGH(mgh)
	v, ok = gaugeValue(t, reg, MetricNameReady, base)
	require.True(t, ok)
	assert.Equal(t, 0.0, v)
	pv, ok := gaugeValue(t, reg, MetricNamePhase, map[string]string{"phase": "Progressing"})
	require.True(t, ok)
	assert.Equal(t, 1.0, pv)
	pv, ok = gaugeValue(t, reg, MetricNamePhase, map[string]string{"phase": "Running"})
	require.True(t, ok)
	assert.Equal(t, 0.0, pv)

	// 5. Error and Uninstalling phases.
	for _, phase := range []v1alpha4.GlobalHubPhaseType{v1alpha4.GlobalHubError, v1alpha4.GlobalHubUninstalling} {
		mgh.Status.Phase = phase
		mgh.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse}}
		hm.SyncMGH(mgh)
		v, ok = gaugeValue(t, reg, MetricNameReady, base)
		require.True(t, ok)
		assert.Equal(t, 0.0, v)
		for _, p := range KnownPhases {
			pv, ok := gaugeValue(t, reg, MetricNamePhase, map[string]string{"phase": p})
			require.True(t, ok)
			if p == string(phase) {
				assert.Equal(t, 1.0, pv)
			} else {
				assert.Equal(t, 0.0, pv)
			}
		}
	}
}

func TestHealthMetrics_ConditionTransitionsAndMissingRemoval(t *testing.T) {
	reg := prometheus.NewRegistry()
	hm := NewHealthMetrics(reg)
	hm.SetActive(true)

	ns, name := "multicluster-global-hub", "mgh"
	mgh := &v1alpha4.MulticlusterGlobalHub{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Status: v1alpha4.MulticlusterGlobalHubStatus{
			Phase: v1alpha4.GlobalHubProgressing,
			Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionFalse},
				{Type: "Database", Status: metav1.ConditionTrue},
				{Type: "BackupLabelAdded", Status: metav1.ConditionUnknown},
			},
		},
	}
	hm.SyncMGH(mgh)

	v, ok := gaugeValue(t, reg, MetricNameStatusCondition,
		map[string]string{"condition": "Ready"})
	require.True(t, ok)
	assert.Equal(t, 0.0, v)

	v, ok = gaugeValue(t, reg, MetricNameStatusCondition,
		map[string]string{"condition": "Database"})
	require.True(t, ok)
	assert.Equal(t, 1.0, v)

	v, ok = gaugeValue(t, reg, MetricNameStatusCondition,
		map[string]string{"condition": "BackupLabelAdded"})
	require.True(t, ok)
	assert.Equal(t, -1.0, v)

	// Missing condition emits no series.
	_, ok = gaugeValue(t, reg, MetricNameStatusCondition,
		map[string]string{"condition": "ACMResourceReady"})
	assert.False(t, ok, "missing condition must not emit a series")

	// Transition Ready -> True and remove BackupLabelAdded -> stale BackupLabelAdded series must be deleted.
	mgh.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue},
		{Type: "Database", Status: metav1.ConditionFalse},
	}
	hm.SyncMGH(mgh)

	v, ok = gaugeValue(t, reg, MetricNameStatusCondition,
		map[string]string{"condition": "Ready"})
	require.True(t, ok)
	assert.Equal(t, 1.0, v)

	v, ok = gaugeValue(t, reg, MetricNameStatusCondition,
		map[string]string{"condition": "Database"})
	require.True(t, ok)
	assert.Equal(t, 0.0, v)

	_, ok = gaugeValue(t, reg, MetricNameStatusCondition,
		map[string]string{"condition": "BackupLabelAdded"})
	assert.False(t, ok, "removed condition series must be deleted")
}

func TestHealthMetrics_ComponentTransitionsAndRemovedCleanup(t *testing.T) {
	reg := prometheus.NewRegistry()
	hm := NewHealthMetrics(reg)
	hm.SetActive(true)

	ns, name := "multicluster-global-hub", "mgh"
	mgh := healthyMGH(ns, name)
	mgh.Status.Components["inventory-api"] = v1alpha4.StatusCondition{
		// Empty Name exercises map-key fallback.
		Type:   "Available",
		Status: metav1.ConditionFalse,
	}
	hm.SyncMGH(mgh)

	// 1 ready + 4 phase + 3 condition + 5 component = 13 series.
	assert.Equal(t, 13, totalSeriesCount(t, reg))

	v, ok := gaugeValue(t, reg, MetricNameComponentStatusCondition, map[string]string{
		"component": "inventory-api", "condition": "Available",
	})
	require.True(t, ok)
	assert.Equal(t, 0.0, v)

	// Transition kafka -> Unknown and remove inventory-api.
	mgh.Status.Components["kafka"] = v1alpha4.StatusCondition{
		Name:   "kafka",
		Type:   "Available",
		Status: metav1.ConditionUnknown,
	}
	delete(mgh.Status.Components, "inventory-api")
	hm.SyncMGH(mgh)

	v, ok = gaugeValue(t, reg, MetricNameComponentStatusCondition, map[string]string{
		"component": "kafka", "condition": "Available",
	})
	require.True(t, ok)
	assert.Equal(t, -1.0, v)

	_, ok = gaugeValue(t, reg, MetricNameComponentStatusCondition, map[string]string{
		"component": "inventory-api", "condition": "Available",
	})
	assert.False(t, ok, "removed component series must be deleted")
}

func TestHealthMetrics_UnknownAndUnlistedValues(t *testing.T) {
	reg := prometheus.NewRegistry()
	hm := NewHealthMetrics(reg)
	hm.SetActive(true)

	ns, name := "multicluster-global-hub", "mgh"
	mgh := &v1alpha4.MulticlusterGlobalHub{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Status: v1alpha4.MulticlusterGlobalHubStatus{
			Phase: v1alpha4.GlobalHubPhaseType("UnexpectedFuturePhase"),
			Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionStatus("Bogus")},
				{Type: "UnlistedCondition", Status: metav1.ConditionTrue},
			},
			Components: map[string]v1alpha4.StatusCondition{
				"kafka": {
					Name:   "kafka",
					Type:   "Available",
					Status: metav1.ConditionStatus("ReconcileError"),
				},
				"multicluster-global-hub-postgres": {
					Name:   "multicluster-global-hub-postgres",
					Type:   "Available",
					Status: metav1.ConditionTrue,
				},
				"unlisted-component": {
					Name:   "unlisted-component",
					Type:   "Available",
					Status: metav1.ConditionTrue,
				},
				"multicluster-global-hub-manager": {
					Name:   "multicluster-global-hub-manager",
					Type:   "UnlistedConditionType",
					Status: metav1.ConditionTrue,
				},
			},
		},
	}
	hm.SyncMGH(mgh)

	// Unlisted phase maps to bounded phase="Unknown"=1 and all known phases=0.
	v, ok := gaugeValue(t, reg, MetricNamePhase, map[string]string{"phase": PhaseUnknown})
	require.True(t, ok)
	assert.Equal(t, 1.0, v)
	_, ok = gaugeValue(t, reg, MetricNamePhase,
		map[string]string{"phase": "UnexpectedFuturePhase"})
	assert.False(t, ok, "unlisted raw phase label must never be emitted")

	// Unrecognized condition status maps to -1 (Unknown); unlisted condition type is dropped.
	v, ok = gaugeValue(t, reg, MetricNameStatusCondition,
		map[string]string{"condition": "Ready"})
	require.True(t, ok)
	assert.Equal(t, -1.0, v)
	_, ok = gaugeValue(t, reg, MetricNameStatusCondition,
		map[string]string{"condition": "UnlistedCondition"})
	assert.False(t, ok)

	// Unrecognized component status maps to -1; deprecated/unlisted components and unlisted types are dropped.
	v, ok = gaugeValue(t, reg, MetricNameComponentStatusCondition, map[string]string{
		"component": "kafka", "condition": "Available",
	})
	require.True(t, ok)
	assert.Equal(t, -1.0, v)
	_, ok = gaugeValue(t, reg, MetricNameComponentStatusCondition, map[string]string{
		"component": "multicluster-global-hub-postgres", "condition": "Available",
	})
	assert.False(t, ok)
	_, ok = gaugeValue(t, reg, MetricNameComponentStatusCondition, map[string]string{
		"component": "unlisted-component", "condition": "Available",
	})
	assert.False(t, ok)
	_, ok = gaugeValue(t, reg, MetricNameComponentStatusCondition, map[string]string{
		"component": "multicluster-global-hub-manager", "condition": "UnlistedConditionType",
	})
	assert.False(t, ok)

	// Transitioning from unknown phase back to a known phase cleans up the stale phase="Unknown" series.
	mgh.Status.Phase = v1alpha4.GlobalHubProgressing
	hm.SyncMGH(mgh)
	_, ok = gaugeValue(t, reg, MetricNamePhase, map[string]string{"phase": PhaseUnknown})
	assert.False(t, ok, "phase=Unknown series must be removed once phase becomes known")
}

func TestHealthMetrics_NoIdentityLabels(t *testing.T) {
	reg := prometheus.NewRegistry()
	hm := NewHealthMetrics(reg)
	hm.SetActive(true)
	hm.SyncMGH(healthyMGH("multicluster-global-hub", "multiclusterglobalhub"))

	families := gatherMetricFamilies(t, reg)
	for _, metricName := range []string{
		MetricNameReady,
		MetricNamePhase,
		MetricNameStatusCondition,
		MetricNameComponentStatusCondition,
	} {
		mf, ok := families[metricName]
		require.True(t, ok, "missing metric family %s", metricName)
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				assert.NotContains(t, []string{"namespace", "name"}, lp.GetName(),
					"%s must not carry MGH identity labels", metricName)
			}
		}
	}
}

func TestHealthMetrics_DeletionCleanup(t *testing.T) {
	reg := prometheus.NewRegistry()
	hm := NewHealthMetrics(reg)
	hm.SetActive(true)

	// Publish a fallback phase and an extra condition so cleanup covers every kind of series.
	mgh := healthyMGH("multicluster-global-hub", "multiclusterglobalhub")
	mgh.Status.Phase = "UnexpectedFuturePhase"
	mgh.Status.Conditions = append(mgh.Status.Conditions,
		metav1.Condition{Type: "Kafka", Status: metav1.ConditionUnknown})
	hm.SyncMGH(mgh)
	assert.Equal(t, 14, totalSeriesCount(t, reg))

	hm.Reset()
	assert.Equal(t, 0, totalSeriesCount(t, reg), "deleting the MGH must remove all custom series")

	// A fresh sync after reset publishes only the new state, with no leftovers.
	hm.SyncMGH(healthyMGH("multicluster-global-hub", "multiclusterglobalhub"))
	assert.Equal(t, 12, totalSeriesCount(t, reg))
	_, ok := gaugeValue(t, reg, MetricNamePhase, map[string]string{"phase": PhaseUnknown})
	assert.False(t, ok)
	_, ok = gaugeValue(t, reg, MetricNameStatusCondition, map[string]string{"condition": "Kafka"})
	assert.False(t, ok)
}

func TestHealthMetrics_NonLeaderSuppressionAndLeaderLoss(t *testing.T) {
	reg := prometheus.NewRegistry()
	hm := NewHealthMetrics(reg)

	// Non-leader by default: SyncMGH must be a no-op.
	assert.False(t, hm.IsActive())
	hm.SyncMGH(healthyMGH("multicluster-global-hub", "mgh"))
	assert.Equal(t, 0, totalSeriesCount(t, reg), "standby non-leader must not emit custom health series")

	// Become leader -> metrics are published.
	hm.SetActive(true)
	assert.True(t, hm.IsActive())
	hm.SyncMGH(healthyMGH("multicluster-global-hub", "mgh"))
	assert.Equal(t, 12, totalSeriesCount(t, reg))

	// Lose leadership -> all series cleared immediately and subsequent syncs suppressed.
	hm.SetActive(false)
	assert.False(t, hm.IsActive())
	assert.Equal(t, 0, totalSeriesCount(t, reg), "leader loss must immediately clear all custom health series")

	hm.SyncMGH(healthyMGH("multicluster-global-hub", "mgh"))
	assert.Equal(t, 0, totalSeriesCount(t, reg), "post-leader-loss sync must remain suppressed")
}

func TestDefaultHealthMetricsRegisteredOnControllerRuntimeRegistry(t *testing.T) {
	t.Cleanup(func() {
		DefaultHealthMetrics.SetActive(false)
	})

	DefaultHealthMetrics.SetActive(true)
	DefaultHealthMetrics.SyncMGH(healthyMGH("multicluster-global-hub", "default-registry-test"))

	families := gatherMetricFamilies(t, ctrlmetrics.Registry)
	assert.Contains(t, families, MetricNameReady)
	assert.Contains(t, families, MetricNamePhase)
	assert.Contains(t, families, MetricNameStatusCondition)
	assert.Contains(t, families, MetricNameComponentStatusCondition)
}
