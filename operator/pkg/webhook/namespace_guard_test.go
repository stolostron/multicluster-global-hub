// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package webhook

import (
	"context"
	"net/http"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/stolostron/multicluster-global-hub/pkg/utils"
)

func guardRequest(op admissionv1.Operation, group, kind, namespace string) admission.Request {
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: op,
		Kind:      metav1.GroupVersionKind{Group: group, Version: "v1alpha1", Kind: kind},
		Namespace: namespace,
		Name:      "test",
		UserInfo:  authenticationv1.UserInfo{Username: "tenant1"},
	}}
}

func TestGuardNamespace(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "multicluster-global-hub")
	ghNamespace := utils.GetDefaultNamespace()
	const tenant = "t1"

	kinds := []struct{ group, kind string }{
		{"operator.open-cluster-management.io", "MulticlusterGlobalHub"},
		{"operator.open-cluster-management.io", "MulticlusterGlobalHubAgent"},
		{"global-hub.open-cluster-management.io", "ManagedClusterMigration"},
	}

	// the handler does not use the client for guarded kinds
	handler := &admissionHandler{}

	for _, k := range kinds {
		t.Run(k.kind+" create in tenant namespace is denied", func(t *testing.T) {
			resp := handler.Handle(context.Background(), guardRequest(admissionv1.Create, k.group, k.kind, tenant))
			if resp.Allowed {
				t.Fatalf("expected %s create in namespace %q to be denied", k.kind, tenant)
			}
			if resp.Result == nil || resp.Result.Code != http.StatusForbidden {
				t.Fatalf("expected a 403 result for a denied %s create, got %+v", k.kind, resp.Result)
			}
		})

		t.Run(k.kind+" create in the operator namespace is allowed", func(t *testing.T) {
			resp := handler.Handle(context.Background(),
				guardRequest(admissionv1.Create, k.group, k.kind, ghNamespace))
			if !resp.Allowed {
				t.Fatalf("expected %s create in the operator namespace to be allowed, got %+v", k.kind, resp.Result)
			}
		})

		for _, op := range []admissionv1.Operation{admissionv1.Update, admissionv1.Delete} {
			t.Run(k.kind+" "+string(op)+" in tenant namespace is allowed", func(t *testing.T) {
				// existing objects must stay updatable and deletable, e.g. to remove finalizers
				resp := handler.Handle(context.Background(), guardRequest(op, k.group, k.kind, tenant))
				if !resp.Allowed {
					t.Fatalf("expected %s %s in namespace %q to be allowed, got %+v", k.kind, op, tenant, resp.Result)
				}
			})
		}

		t.Run(k.kind+" from another API group is not guarded", func(t *testing.T) {
			resp := handler.Handle(context.Background(),
				guardRequest(admissionv1.Create, "example.com", k.kind, tenant))
			if !resp.Allowed {
				t.Fatalf("expected %s in another API group to be allowed, got %+v", k.kind, resp.Result)
			}
		})
	}
}

func TestGuardNamespaceDenialDoesNotLeakNamespace(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "secret-gh-namespace")
	resp := guardNamespace(guardRequest(admissionv1.Create, "operator.open-cluster-management.io",
		"MulticlusterGlobalHub", "t1"))
	if resp.Allowed {
		t.Fatal("expected the create to be denied")
	}
	if resp.Result == nil {
		t.Fatal("expected a result message on denial")
	}
	if got := resp.Result.Message; got == "" || strings.Contains(got, "secret-gh-namespace") {
		t.Fatalf("expected a denial message that does not name the operator namespace, got %q", got)
	}
}
