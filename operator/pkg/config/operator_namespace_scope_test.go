// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package config

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha1"
	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
)

// These tests cover CVE-2026-133354: OLM aggregates create rights on the global hub custom
// resources into the default admin/edit roles, so a namespace tenant can create them in any
// namespace. Only the copies in the operator namespace may be honored.

const (
	scopeOperatorNamespace = "gh-operator-ns"
	scopeTenantNamespace   = "tenant-ns"
)

func newScopeScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme, v1alpha4.AddToScheme, v1alpha1.AddToScheme, migrationv1alpha1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatalf("failed to build scheme: %v", err)
		}
	}
	return scheme
}

func mghIn(namespace, name string) *v1alpha4.MulticlusterGlobalHub {
	return &v1alpha4.MulticlusterGlobalHub{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
}

func mghaIn(namespace, name string) *v1alpha1.MulticlusterGlobalHubAgent {
	return &v1alpha1.MulticlusterGlobalHubAgent{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
}

func TestGetMulticlusterGlobalHubIgnoresOtherNamespaces(t *testing.T) {
	t.Setenv("POD_NAMESPACE", scopeOperatorNamespace)

	tests := []struct {
		name     string
		objects  []client.Object
		wantName string // empty means no singleton is returned
	}{
		{
			name:    "tenant instance only is never selected",
			objects: []client.Object{mghIn(scopeTenantNamespace, "tenant")},
		},
		{
			name: "tenant instance does not block the operator namespace instance",
			objects: []client.Object{
				mghIn(scopeOperatorNamespace, "admin"),
				mghIn(scopeTenantNamespace, "tenant"),
			},
			wantName: "admin",
		},
		{
			name: "two instances in the operator namespace keep the existing no-singleton behavior",
			objects: []client.Object{
				mghIn(scopeOperatorNamespace, "admin"),
				mghIn(scopeOperatorNamespace, "admin2"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(newScopeScheme(t)).WithObjects(tt.objects...).Build()
			got, err := GetMulticlusterGlobalHub(context.Background(), c)
			if err != nil {
				t.Fatalf("GetMulticlusterGlobalHub() error = %v", err)
			}
			if got == nil {
				assertSingleton(t, false, "", "", tt.wantName)
				return
			}
			assertSingleton(t, true, got.Namespace, got.Name, tt.wantName)
		})
	}
}

func TestGetMulticlusterGlobalHubAgentIgnoresOtherNamespaces(t *testing.T) {
	t.Setenv("POD_NAMESPACE", scopeOperatorNamespace)

	tests := []struct {
		name     string
		objects  []client.Object
		wantName string
	}{
		{
			name:    "tenant agent only is never selected",
			objects: []client.Object{mghaIn(scopeTenantNamespace, "tenant")},
		},
		{
			name: "tenant agent does not block the operator namespace agent",
			objects: []client.Object{
				mghaIn(scopeOperatorNamespace, "admin"),
				mghaIn(scopeTenantNamespace, "tenant"),
			},
			wantName: "admin",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(newScopeScheme(t)).WithObjects(tt.objects...).Build()
			got, err := GetMulticlusterGlobalHubAgent(context.Background(), c)
			if err != nil {
				t.Fatalf("GetMulticlusterGlobalHubAgent() error = %v", err)
			}
			if got == nil {
				assertSingleton(t, false, "", "", tt.wantName)
				return
			}
			assertSingleton(t, true, got.Namespace, got.Name, tt.wantName)
		})
	}
}

// assertSingleton checks the lookup result; wantName == "" means no singleton is expected.
func assertSingleton(t *testing.T, found bool, gotNamespace, gotName, wantName string) {
	t.Helper()
	if wantName == "" {
		if found {
			t.Fatalf("expected no singleton, got %s/%s", gotNamespace, gotName)
		}
		return
	}
	if !found {
		t.Fatalf("expected singleton %s/%s, got none", scopeOperatorNamespace, wantName)
	}
	if gotName != wantName || gotNamespace != scopeOperatorNamespace {
		t.Fatalf("expected singleton %s/%s, got %s/%s", scopeOperatorNamespace, wantName, gotNamespace, gotName)
	}
}

func TestOperatorNamespacePredicate(t *testing.T) {
	t.Setenv("POD_NAMESPACE", scopeOperatorNamespace)

	own := mghIn(scopeOperatorNamespace, "admin")
	tenant := mghIn(scopeTenantNamespace, "tenant")

	for _, tc := range []struct {
		name string
		obj  client.Object
		want bool
	}{
		{name: "operator namespace", obj: own, want: true},
		{name: "tenant namespace", obj: tenant, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := MGHPred.Create(event.CreateEvent{Object: tc.obj}); got != tc.want {
				t.Errorf("Create() = %v, want %v", got, tc.want)
			}
			if got := MGHPred.Update(event.UpdateEvent{ObjectOld: tc.obj, ObjectNew: tc.obj}); got != tc.want {
				t.Errorf("Update() = %v, want %v", got, tc.want)
			}
			if got := MGHPred.Delete(event.DeleteEvent{Object: tc.obj}); got != tc.want {
				t.Errorf("Delete() = %v, want %v", got, tc.want)
			}
			if got := OperatorNamespacePred.Generic(event.GenericEvent{Object: tc.obj}); got != tc.want {
				t.Errorf("Generic() = %v, want %v", got, tc.want)
			}
		})
	}

	if InOperatorNamespace(nil) {
		t.Error("InOperatorNamespace(nil) = true, want false")
	}
}
