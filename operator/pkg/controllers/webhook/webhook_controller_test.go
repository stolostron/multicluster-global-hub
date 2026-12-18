/*
Copyright 2026 Red Hat, Inc.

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

package webhook

import (
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/stolostron/multicluster-global-hub/pkg/constants"
)

func ownerLabels() map[string]string {
	return map[string]string{
		constants.GlobalHubOwnerLabelKey: constants.GHOperatorOwnerLabelVal,
	}
}

func mutatingWebhookConfiguration(webhooks []admissionregistrationv1.MutatingWebhook,
	labels map[string]string,
) *admissionregistrationv1.MutatingWebhookConfiguration {
	return &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "multicluster-global-hub-mutating",
			Namespace: "multicluster-global-hub",
			Labels:    labels,
		},
		Webhooks: webhooks,
	}
}

func twoWebhooks() []admissionregistrationv1.MutatingWebhook {
	return []admissionregistrationv1.MutatingWebhook{
		{
			Name: "global-hub.open-cluster-management.io",
			Rules: []admissionregistrationv1.RuleWithOperations{
				{
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{"cluster.open-cluster-management.io"},
						APIVersions: []string{"v1"},
						Resources:   []string{"managedclusters"},
					},
				},
			},
			ClientConfig: admissionregistrationv1.WebhookClientConfig{
				Service: &admissionregistrationv1.ServiceReference{
					Name:      "multicluster-global-hub-webhook",
					Namespace: "multicluster-global-hub",
					Port:      ptr32(443),
					Path:      strPtr("/mutating"),
				},
			},
		},
		{
			Name: "guard.global-hub.open-cluster-management.io",
			Rules: []admissionregistrationv1.RuleWithOperations{
				{
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{"operator.open-cluster-management.io"},
						APIVersions: []string{"*"},
						Resources:   []string{"multiclusterglobalhubs", "multiclusterglobalhubagents"},
					},
				},
			},
			ClientConfig: admissionregistrationv1.WebhookClientConfig{
				Service: &admissionregistrationv1.ServiceReference{
					Name:      "multicluster-global-hub-webhook",
					Namespace: "multicluster-global-hub",
					Port:      ptr32(443),
					Path:      strPtr("/mutating"),
				},
			},
		},
	}
}

func ptr32(i int32) *int32 {
	return &i
}

func strPtr(s string) *string {
	return &s
}

func TestWebhookPredUpdate(t *testing.T) {
	tests := []struct {
		name   string
		old    *admissionregistrationv1.MutatingWebhookConfiguration
		new    *admissionregistrationv1.MutatingWebhookConfiguration
		labels map[string]string
		want   bool
	}{
		{
			name:   "identical webhook configurations - no reconcile",
			old:    mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			new:    mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			labels: ownerLabels(),
			want:   false,
		},
		{
			name:   "no owner label - no reconcile",
			old:    mutatingWebhookConfiguration(twoWebhooks(), nil),
			new:    mutatingWebhookConfiguration(twoWebhooks(), nil),
			labels: nil,
			want:   false,
		},
		{
			name:   "entry count changed - reconcile",
			old:    mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			new:    mutatingWebhookConfiguration(twoWebhooks()[:1], ownerLabels()),
			labels: ownerLabels(),
			want:   true,
		},
		{
			name: "drift in the first entry rules - reconcile",
			old:  mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			new: mutatingWebhookConfiguration(func() []admissionregistrationv1.MutatingWebhook {
				webhooks := twoWebhooks()
				webhooks[0].Rules[0].Resources = []string{"managedclusters", "managedclustersets"}
				return webhooks
			}(), ownerLabels()),
			labels: ownerLabels(),
			want:   true,
		},
		{
			name: "drift in the second entry name - reconcile",
			old:  mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			new: mutatingWebhookConfiguration(func() []admissionregistrationv1.MutatingWebhook {
				webhooks := twoWebhooks()
				webhooks[1].Name = "renamed.global-hub.open-cluster-management.io"
				return webhooks
			}(), ownerLabels()),
			labels: ownerLabels(),
			want:   true,
		},
		{
			name: "drift in the second entry rules - reconcile",
			old:  mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			new: mutatingWebhookConfiguration(func() []admissionregistrationv1.MutatingWebhook {
				webhooks := twoWebhooks()
				webhooks[1].Rules[0].Resources = []string{"managedclustermigrations"}
				return webhooks
			}(), ownerLabels()),
			labels: ownerLabels(),
			want:   true,
		},
		{
			name: "drift in the second entry failurePolicy - reconcile",
			old:  mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			new: mutatingWebhookConfiguration(func() []admissionregistrationv1.MutatingWebhook {
				webhooks := twoWebhooks()
				ignorePolicy := admissionregistrationv1.Ignore
				webhooks[1].FailurePolicy = &ignorePolicy
				return webhooks
			}(), ownerLabels()),
			labels: ownerLabels(),
			want:   true,
		},
		{
			name: "drift in the first entry failurePolicy - reconcile",
			old:  mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			new: mutatingWebhookConfiguration(func() []admissionregistrationv1.MutatingWebhook {
				webhooks := twoWebhooks()
				ignorePolicy := admissionregistrationv1.Ignore
				webhooks[0].FailurePolicy = &ignorePolicy
				return webhooks
			}(), ownerLabels()),
			labels: ownerLabels(),
			want:   true,
		},
		{
			name: "drift in the second entry matchPolicy - reconcile",
			old:  mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			new: mutatingWebhookConfiguration(func() []admissionregistrationv1.MutatingWebhook {
				webhooks := twoWebhooks()
				exactMatch := admissionregistrationv1.Exact
				webhooks[1].MatchPolicy = &exactMatch
				return webhooks
			}(), ownerLabels()),
			labels: ownerLabels(),
			want:   true,
		},
		{
			name: "drift in the second entry namespaceSelector - reconcile",
			old:  mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			new: mutatingWebhookConfiguration(func() []admissionregistrationv1.MutatingWebhook {
				webhooks := twoWebhooks()
				// a selector that excludes the tenant namespaces would silently
				// disable the guard, so drift on it must reconcile
				webhooks[1].NamespaceSelector = &metav1.LabelSelector{
					MatchLabels: map[string]string{"tenant": "excluded"},
				}
				return webhooks
			}(), ownerLabels()),
			labels: ownerLabels(),
			want:   true,
		},
		{
			name: "drift in the second entry objectSelector - reconcile",
			old:  mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			new: mutatingWebhookConfiguration(func() []admissionregistrationv1.MutatingWebhook {
				webhooks := twoWebhooks()
				webhooks[1].ObjectSelector = &metav1.LabelSelector{
					MatchLabels: map[string]string{"tenant": "excluded"},
				}
				return webhooks
			}(), ownerLabels()),
			labels: ownerLabels(),
			want:   true,
		},
		{
			name: "drift in the second entry service - reconcile",
			old:  mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			new: mutatingWebhookConfiguration(func() []admissionregistrationv1.MutatingWebhook {
				webhooks := twoWebhooks()
				webhooks[1].ClientConfig.Service.Namespace = "rogue-namespace"
				return webhooks
			}(), ownerLabels()),
			labels: ownerLabels(),
			want:   true,
		},
		{
			name:   "both webhook lists empty - no reconcile",
			old:    mutatingWebhookConfiguration(nil, ownerLabels()),
			new:    mutatingWebhookConfiguration(nil, ownerLabels()),
			labels: ownerLabels(),
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := webhookPred.UpdateFunc(event.UpdateEvent{
				ObjectOld: tt.old,
				ObjectNew: tt.new,
			})
			if got != tt.want {
				t.Errorf("%s: webhookPred.UpdateFunc must return %v (drift on the owned "+
					"MutatingWebhookConfiguration must reconcile), got %v", tt.name, tt.want, got)
			}
		})
	}
}

func TestWebhookPredCreate(t *testing.T) {
	// CreateFunc always returns false: the webhook controller reconciles on MGH and
	// webhook-configuration drift, and the MutatingWebhookConfiguration is created by
	// the controller itself, so a first observation must not enqueue a reconcile.
	tests := []struct {
		name   string
		object *admissionregistrationv1.MutatingWebhookConfiguration
		labels map[string]string
		want   bool
	}{
		{
			name:   "owned webhook configuration created - no reconcile",
			object: mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			labels: ownerLabels(),
			want:   false,
		},
		{
			name:   "webhook configuration without the owner label created - no reconcile",
			object: mutatingWebhookConfiguration(twoWebhooks(), nil),
			labels: nil,
			want:   false,
		},
		{
			name:   "empty webhook configuration created - no reconcile",
			object: mutatingWebhookConfiguration(nil, ownerLabels()),
			labels: ownerLabels(),
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := webhookPred.CreateFunc(event.CreateEvent{
				Object: tt.object,
			})
			if got != tt.want {
				t.Errorf("%s: webhookPred.CreateFunc must return %v (a first observation of the "+
					"webhook configuration never enqueues a reconcile), got %v", tt.name, tt.want, got)
			}
		})
	}
}

func TestWebhookPredDelete(t *testing.T) {
	tests := []struct {
		name   string
		object *admissionregistrationv1.MutatingWebhookConfiguration
		want   bool
	}{
		{
			name:   "owned webhook configuration deleted - reconcile",
			object: mutatingWebhookConfiguration(twoWebhooks(), ownerLabels()),
			want:   true,
		},
		{
			name:   "webhook configuration without the owner label deleted - no reconcile",
			object: mutatingWebhookConfiguration(twoWebhooks(), nil),
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := webhookPred.DeleteFunc(event.DeleteEvent{
				Object: tt.object,
			})
			if got != tt.want {
				t.Errorf("%s: webhookPred.DeleteFunc must return %v (only deleting an owned "+
					"webhook configuration enqueues a reconcile), got %v", tt.name, tt.want, got)
			}
		})
	}
}
