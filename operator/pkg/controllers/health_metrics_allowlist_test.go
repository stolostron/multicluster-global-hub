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

package controllers

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/config"
	operatormetrics "github.com/stolostron/multicluster-global-hub/operator/pkg/metrics"
)

func TestHealthMetricsAllowlistsMatchConfigConstants(t *testing.T) {
	for _, phase := range []v1alpha4.GlobalHubPhaseType{
		v1alpha4.GlobalHubRunning,
		v1alpha4.GlobalHubProgressing,
		v1alpha4.GlobalHubUninstalling,
		v1alpha4.GlobalHubError,
	} {
		assert.Contains(t, operatormetrics.KnownPhases, string(phase))
	}

	for _, condType := range []string{
		config.CONDITION_TYPE_GLOBALHUB_READY,
		config.CONDITION_TYPE_DATABASE,
		config.CONDITION_TYPE_RETENTION_PARSED,
		config.CONDITION_TYPE_ACM_RESOURCE_READY,
		config.CONDITION_TYPE_BACKUP,
		config.CONDITION_TYPE_INVENTORY_AVAILABLE,
		config.CONDITION_TYPE_KAFKA,
	} {
		_, ok := operatormetrics.AllowedConditionTypes[condType]
		assert.True(t, ok, "condition type %q missing from metrics allowlist", condType)
	}

	for _, compName := range []string{
		config.COMPONENTS_KAFKA_NAME,
		config.COMPONENTS_POSTGRES_NAME,
		config.COMPONENTS_MANAGER_NAME,
		config.COMPONENTS_AGENT_NAME,
		config.COMPONENTS_GRAFANA_NAME,
		config.COMPONENTS_INVENTORY_API_NAME,
		config.COMPONENTS_SPICEDB_OPERATOR_NAME,
	} {
		_, ok := operatormetrics.AllowedComponentNames[compName]
		assert.True(t, ok, "component name %q missing from metrics allowlist", compName)
	}

	_, ok := operatormetrics.AllowedComponentConditionTypes[config.COMPONENTS_AVAILABLE]
	assert.True(t, ok)
}
