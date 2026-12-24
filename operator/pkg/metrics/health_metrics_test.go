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
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/config"
)

func TestHealthCollector(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "multicluster-global-hub")
	mgh := func(name string, status v1alpha4.MulticlusterGlobalHubStatus) v1alpha4.MulticlusterGlobalHub {
		return v1alpha4.MulticlusterGlobalHub{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "multicluster-global-hub"},
			Status:     status,
		}
	}
	otherNamespace := func(mgh v1alpha4.MulticlusterGlobalHub) v1alpha4.MulticlusterGlobalHub {
		mgh.Namespace = "other"
		return mgh
	}
	ready := func(status metav1.ConditionStatus) metav1.Condition {
		return metav1.Condition{Type: config.CONDITION_TYPE_GLOBALHUB_READY, Status: status}
	}

	tests := []struct {
		name string
		mghs []v1alpha4.MulticlusterGlobalHub
		want string
	}{
		{name: "no instance"},
		{
			name: "multiple instances",
			mghs: []v1alpha4.MulticlusterGlobalHub{
				mgh("mgh1", v1alpha4.MulticlusterGlobalHubStatus{Phase: v1alpha4.GlobalHubRunning}),
				mgh("mgh2", v1alpha4.MulticlusterGlobalHubStatus{Phase: v1alpha4.GlobalHubRunning}),
			},
		},
		{
			name: "instance in another namespace doesn't supply metrics",
			mghs: []v1alpha4.MulticlusterGlobalHub{
				otherNamespace(mgh("mgh", v1alpha4.MulticlusterGlobalHubStatus{Phase: v1alpha4.GlobalHubRunning})),
			},
		},
		{
			name: "instance in another namespace doesn't suppress metrics",
			mghs: []v1alpha4.MulticlusterGlobalHub{
				mgh("mgh", v1alpha4.MulticlusterGlobalHubStatus{Phase: v1alpha4.GlobalHubError}),
				otherNamespace(mgh("mgh", v1alpha4.MulticlusterGlobalHubStatus{Phase: v1alpha4.GlobalHubRunning})),
			},
			want: `
multicluster_global_hub_phase{phase="Error"} 1
multicluster_global_hub_phase{phase="Progressing"} 0
multicluster_global_hub_phase{phase="Running"} 0
multicluster_global_hub_phase{phase="Uninstalling"} 0
multicluster_global_hub_ready 0
`,
		},
		{
			name: "healthy, unlisted components and conditions ignored",
			mghs: []v1alpha4.MulticlusterGlobalHub{mgh("mgh", v1alpha4.MulticlusterGlobalHubStatus{
				Phase: v1alpha4.GlobalHubRunning,
				Conditions: []metav1.Condition{
					ready(metav1.ConditionTrue),
					{Type: "Degraded", Status: metav1.ConditionTrue},
				},
				Components: map[string]v1alpha4.StatusCondition{
					config.COMPONENTS_MANAGER_NAME: {Type: "Available", Status: metav1.ConditionFalse},
					config.COMPONENTS_KAFKA_NAME:   {Type: "Degraded", Status: metav1.ConditionTrue},
					"other":                        {Type: "Available", Status: metav1.ConditionTrue},
				},
			})},
			want: `
multicluster_global_hub_component_status_condition{component="multicluster-global-hub-manager",condition="Available",status="false"} 1
multicluster_global_hub_component_status_condition{component="multicluster-global-hub-manager",condition="Available",status="true"} 0
multicluster_global_hub_component_status_condition{component="multicluster-global-hub-manager",condition="Available",status="unknown"} 0
multicluster_global_hub_phase{phase="Error"} 0
multicluster_global_hub_phase{phase="Progressing"} 0
multicluster_global_hub_phase{phase="Running"} 1
multicluster_global_hub_phase{phase="Uninstalling"} 0
multicluster_global_hub_ready 1
multicluster_global_hub_status_condition{condition="Ready",status="false"} 0
multicluster_global_hub_status_condition{condition="Ready",status="true"} 1
multicluster_global_hub_status_condition{condition="Ready",status="unknown"} 0
`,
		},
		{
			name: "running but not ready, duplicate condition ignored",
			mghs: []v1alpha4.MulticlusterGlobalHub{mgh("mgh", v1alpha4.MulticlusterGlobalHubStatus{
				Phase:      v1alpha4.GlobalHubRunning,
				Conditions: []metav1.Condition{ready(metav1.ConditionFalse), ready(metav1.ConditionTrue)},
			})},
			want: `
multicluster_global_hub_phase{phase="Error"} 0
multicluster_global_hub_phase{phase="Progressing"} 0
multicluster_global_hub_phase{phase="Running"} 1
multicluster_global_hub_phase{phase="Uninstalling"} 0
multicluster_global_hub_ready 0
multicluster_global_hub_status_condition{condition="Ready",status="false"} 1
multicluster_global_hub_status_condition{condition="Ready",status="true"} 0
multicluster_global_hub_status_condition{condition="Ready",status="unknown"} 0
`,
		},
		{
			name: "unknown phase and status",
			mghs: []v1alpha4.MulticlusterGlobalHub{mgh("mgh", v1alpha4.MulticlusterGlobalHubStatus{
				Phase:      "Paused",
				Conditions: []metav1.Condition{ready("unexpected")},
			})},
			want: `
multicluster_global_hub_phase{phase="Error"} 0
multicluster_global_hub_phase{phase="Progressing"} 0
multicluster_global_hub_phase{phase="Running"} 0
multicluster_global_hub_phase{phase="Uninstalling"} 0
multicluster_global_hub_phase{phase="Unknown"} 1
multicluster_global_hub_ready 0
multicluster_global_hub_status_condition{condition="Ready",status="false"} 0
multicluster_global_hub_status_condition{condition="Ready",status="true"} 0
multicluster_global_hub_status_condition{condition="Ready",status="unknown"} 1
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(config.GetRuntimeScheme()).
				WithLists(&v1alpha4.MulticlusterGlobalHubList{Items: tt.mghs}).Build()
			// pedantic registry, it also fails on duplicate series
			out, err := testutil.CollectAndFormat(&healthCollector{client: c}, expfmt.TypeTextPlain,
				"multicluster_global_hub_ready", "multicluster_global_hub_phase",
				"multicluster_global_hub_status_condition", "multicluster_global_hub_component_status_condition")
			require.NoError(t, err)

			var got []string
			for line := range strings.Lines(string(out)) {
				if !strings.HasPrefix(line, "#") {
					got = append(got, line)
				}
			}
			assert.Equal(t, strings.TrimPrefix(tt.want, "\n"), strings.Join(got, ""))
		})
	}
}
