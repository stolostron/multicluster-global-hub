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

package config

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha1"
	globalhubv1alpha4 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
)

// The operand CRs are Namespaced, so they can be created in any namespace the caller has
// access to. The singleton lookups must only ever honor one from the operator's own namespace:
// a CR elsewhere must neither be adopted as the singleton nor break the len() == 1 check and
// stall reconcile of the real instance.

const (
	operatorNamespace = "multicluster-global-hub"
	tenantNamespace   = "tenant-project"
)

func singletonScopeScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := globalhubv1alpha4.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(MulticlusterGlobalHub) error = %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(MulticlusterGlobalHubAgent) error = %v", err)
	}
	return scheme
}

func TestGetMulticlusterGlobalHubIgnoresForeignNamespace(t *testing.T) {
	t.Setenv("POD_NAMESPACE", operatorNamespace)
	scheme := singletonScopeScheme(t)

	tests := []struct {
		name      string
		objects   []*globalhubv1alpha4.MulticlusterGlobalHub
		wantFound bool
		wantNs    string
	}{
		{
			name: "tenant CR alone is not honored as the singleton",
			objects: []*globalhubv1alpha4.MulticlusterGlobalHub{
				{ObjectMeta: metav1.ObjectMeta{Name: "rogue", Namespace: tenantNamespace}},
			},
			wantFound: false,
		},
		{
			name: "tenant CR does not shadow the admin CR",
			objects: []*globalhubv1alpha4.MulticlusterGlobalHub{
				{ObjectMeta: metav1.ObjectMeta{Name: "mgh", Namespace: operatorNamespace}},
				{ObjectMeta: metav1.ObjectMeta{Name: "rogue", Namespace: tenantNamespace}},
			},
			wantFound: true,
			wantNs:    operatorNamespace,
		},
		{
			name: "tenant CR does not freeze reconcile of the admin CR",
			objects: []*globalhubv1alpha4.MulticlusterGlobalHub{
				{ObjectMeta: metav1.ObjectMeta{Name: "mgh", Namespace: operatorNamespace}},
				{ObjectMeta: metav1.ObjectMeta{Name: "rogue-a", Namespace: tenantNamespace}},
				{ObjectMeta: metav1.ObjectMeta{Name: "rogue-b", Namespace: "another-tenant"}},
			},
			wantFound: true,
			wantNs:    operatorNamespace,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme)
			for _, obj := range tt.objects {
				builder = builder.WithObjects(obj)
			}

			mgh, err := GetMulticlusterGlobalHub(context.Background(), builder.Build())
			if err != nil {
				t.Fatalf("GetMulticlusterGlobalHub() error = %v", err)
			}

			if !tt.wantFound {
				if mgh != nil {
					t.Fatalf("expected no singleton, got CR %q in namespace %q", mgh.Name, mgh.Namespace)
				}
				return
			}

			if mgh == nil {
				t.Fatal("expected the admin CR to be returned, got nil - a tenant CR froze reconcile")
			}
			if mgh.Namespace != tt.wantNs {
				t.Fatalf("singleton namespace = %q, want %q", mgh.Namespace, tt.wantNs)
			}
		})
	}
}

func TestGetMulticlusterGlobalHubAgentIgnoresForeignNamespace(t *testing.T) {
	t.Setenv("POD_NAMESPACE", operatorNamespace)
	scheme := singletonScopeScheme(t)

	tests := []struct {
		name      string
		objects   []*v1alpha1.MulticlusterGlobalHubAgent
		wantFound bool
		wantNs    string
	}{
		{
			name: "tenant CR alone is not honored as the singleton",
			objects: []*v1alpha1.MulticlusterGlobalHubAgent{
				{ObjectMeta: metav1.ObjectMeta{Name: "rogue", Namespace: tenantNamespace}},
			},
			wantFound: false,
		},
		{
			name: "tenant CR does not shadow the admin CR",
			objects: []*v1alpha1.MulticlusterGlobalHubAgent{
				{ObjectMeta: metav1.ObjectMeta{Name: "mgha", Namespace: operatorNamespace}},
				{ObjectMeta: metav1.ObjectMeta{Name: "rogue", Namespace: tenantNamespace}},
			},
			wantFound: true,
			wantNs:    operatorNamespace,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme)
			for _, obj := range tt.objects {
				builder = builder.WithObjects(obj)
			}

			mgha, err := GetMulticlusterGlobalHubAgent(context.Background(), builder.Build())
			if err != nil {
				t.Fatalf("GetMulticlusterGlobalHubAgent() error = %v", err)
			}

			if !tt.wantFound {
				if mgha != nil {
					t.Fatalf("expected no singleton, got CR %q in namespace %q", mgha.Name, mgha.Namespace)
				}
				return
			}

			if mgha == nil {
				t.Fatal("expected the admin CR to be returned, got nil - a tenant CR froze reconcile")
			}
			if mgha.Namespace != tt.wantNs {
				t.Fatalf("singleton namespace = %q, want %q", mgha.Namespace, tt.wantNs)
			}
		})
	}
}

// MGHPred guards every controller that watches the operand CRs, so it must drop events
// originating outside the operator's namespace.
func TestMGHPredFiltersForeignNamespace(t *testing.T) {
	t.Setenv("POD_NAMESPACE", operatorNamespace)

	admin := &globalhubv1alpha4.MulticlusterGlobalHub{
		ObjectMeta: metav1.ObjectMeta{Name: "mgh", Namespace: operatorNamespace},
	}
	rogue := &globalhubv1alpha4.MulticlusterGlobalHub{
		ObjectMeta: metav1.ObjectMeta{Name: "rogue", Namespace: tenantNamespace},
	}

	if !MGHPred.Create(event.CreateEvent{Object: admin}) {
		t.Error("MGHPred dropped a create event from the operator namespace")
	}
	if MGHPred.Create(event.CreateEvent{Object: rogue}) {
		t.Error("MGHPred accepted a create event from a foreign namespace")
	}

	if !MGHPred.Update(event.UpdateEvent{ObjectNew: admin}) {
		t.Error("MGHPred dropped an update event from the operator namespace")
	}
	if MGHPred.Update(event.UpdateEvent{ObjectNew: rogue}) {
		t.Error("MGHPred accepted an update event from a foreign namespace")
	}

	if !MGHPred.Delete(event.DeleteEvent{Object: admin}) {
		t.Error("MGHPred dropped a delete event from the operator namespace")
	}
	if MGHPred.Delete(event.DeleteEvent{Object: rogue}) {
		t.Error("MGHPred accepted a delete event from a foreign namespace")
	}
}
