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
	"context"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/config"
	"github.com/stolostron/multicluster-global-hub/pkg/logger"
)

const cacheReadTimeout = 5 * time.Second

var log = logger.DefaultZapLogger()

var (
	readyDesc = prometheus.NewDesc("multicluster_global_hub_ready",
		"Indicates whether the MulticlusterGlobalHub instance is ready "+
			"(1 when phase is Running and Ready condition is True, 0 otherwise).",
		nil, nil)
	phaseDesc = prometheus.NewDesc("multicluster_global_hub_phase",
		"Current lifecycle phase of the MulticlusterGlobalHub instance "+
			"(1 for the active phase, 0 for inactive known phases).",
		[]string{"phase"}, nil)
	conditionDesc = prometheus.NewDesc("multicluster_global_hub_status_condition",
		"Status of a MulticlusterGlobalHub condition "+
			"(1 for the active status label among true, false, unknown; 0 otherwise).",
		[]string{"condition", "status"}, nil)
	componentConditionDesc = prometheus.NewDesc("multicluster_global_hub_component_status_condition",
		"Status of a MulticlusterGlobalHub component condition "+
			"(1 for the active status label among true, false, unknown; 0 otherwise).",
		[]string{"component", "condition", "status"}, nil)

	knownPhases = []string{
		string(v1alpha4.GlobalHubRunning),
		string(v1alpha4.GlobalHubProgressing),
		string(v1alpha4.GlobalHubUninstalling),
		string(v1alpha4.GlobalHubError),
	}
	knownStatuses = []string{"true", "false", "unknown"}

	// Conditions and components that aren't listed are not exposed. Adding one adds metric series, so it
	// needs a cardinality review and an update of development.md.
	exposedConditions = []string{
		config.CONDITION_TYPE_GLOBALHUB_READY,
		config.CONDITION_TYPE_DATABASE,
		config.CONDITION_TYPE_ACM_RESOURCE_READY,
		config.CONDITION_TYPE_BACKUP,
	}
	exposedComponents = []string{
		config.COMPONENTS_KAFKA_NAME,
		config.COMPONENTS_POSTGRES_NAME,
		config.COMPONENTS_MANAGER_NAME,
		config.COMPONENTS_GRAFANA_NAME,
		config.COMPONENTS_INVENTORY_API_NAME,
	}
)

// healthCollector reports the health of the MulticlusterGlobalHub from its cached status on each scrape.
type healthCollector struct {
	client client.Client
}

// AddHealthMetricsCollector publishes the health metrics once this replica is elected. There is no
// need to unregister them, because the operator exits when it loses the leadership.
func AddHealthMetricsCollector(mgr ctrl.Manager) error {
	// a RunnableFunc only runs on the leader
	return mgr.Add(manager.RunnableFunc(func(context.Context) error {
		return ctrlmetrics.Registry.Register(&healthCollector{client: mgr.GetClient()})
	}))
}

func (c *healthCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- readyDesc
	ch <- phaseDesc
	ch <- conditionDesc
	ch <- componentConditionDesc
}

func (c *healthCollector) Collect(ch chan<- prometheus.Metric) {
	// the cached read blocks until the informer has synced
	ctx, cancel := context.WithTimeout(context.Background(), cacheReadTimeout)
	defer cancel()
	mgh, err := config.GetMulticlusterGlobalHub(ctx, c.client)
	if err != nil {
		log.Errorf("failed to get MulticlusterGlobalHub for health metrics: %v", err)
		return
	}
	if mgh == nil {
		return
	}
	status := mgh.Status

	ready := 0.0
	if status.Phase == v1alpha4.GlobalHubRunning &&
		meta.IsStatusConditionTrue(status.Conditions, config.CONDITION_TYPE_GLOBALHUB_READY) {
		ready = 1
	}
	ch <- prometheus.MustNewConstMetric(readyDesc, prometheus.GaugeValue, ready)

	collectStates(ch, phaseDesc, knownPhases, string(status.Phase))
	if !slices.Contains(knownPhases, string(status.Phase)) {
		ch <- prometheus.MustNewConstMetric(phaseDesc, prometheus.GaugeValue, 1, "Unknown")
	}

	for _, condType := range exposedConditions {
		if cond := meta.FindStatusCondition(status.Conditions, condType); cond != nil {
			collectStates(ch, conditionDesc, knownStatuses, statusLabel(cond.Status), condType)
		}
	}
	for _, name := range exposedComponents {
		if cond, ok := status.Components[name]; ok && cond.Type == config.COMPONENTS_AVAILABLE {
			collectStates(ch, componentConditionDesc, knownStatuses, statusLabel(cond.Status), name, cond.Type)
		}
	}
}

// collectStates emits one series per state, with the value 1 only for the active one.
func collectStates(ch chan<- prometheus.Metric, desc *prometheus.Desc, states []string, active string,
	labels ...string,
) {
	for _, state := range states {
		value := 0.0
		if state == active {
			value = 1
		}
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, append(labels, state)...)
	}
}

func statusLabel(status metav1.ConditionStatus) string {
	if status == metav1.ConditionTrue || status == metav1.ConditionFalse {
		return strings.ToLower(string(status))
	}
	return "unknown"
}
