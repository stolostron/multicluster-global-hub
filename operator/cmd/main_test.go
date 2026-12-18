package main

import (
	"context"
	"fmt"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	globalhubv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha1"
	globalhubv1alpha4 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/config"
)

func TestDetectOLMVersion(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add scheme: %v", err)
	}

	tests := []struct {
		name     string
		envVar   string
		crdName  string
		expected string
	}{
		{
			name:     "OLMv0 detected via env var",
			envVar:   "my-operator",
			expected: config.OLMVersionV0,
		},
		{
			name:     "OLMv1 detected via CRD",
			crdName:  "clusterextensions.olm.operatorframework.io",
			expected: config.OLMVersionV1,
		},
		{
			name:     "OLMv0 detected via CRD",
			crdName:  "subscriptions.operators.coreos.com",
			expected: config.OLMVersionV0,
		},
		{
			name:     "no OLM detected",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envVar != "" {
				t.Setenv("OPERATOR_CONDITION_NAME", tt.envVar)
			}

			var objs []runtime.Object
			if tt.crdName != "" {
				objs = append(objs, &apiextensionsv1.CustomResourceDefinition{
					ObjectMeta: metav1.ObjectMeta{Name: tt.crdName},
				})
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
			result, err := detectOLMVersion(context.Background(), c)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

func TestWarnMisplacedResources(t *testing.T) {
	scheme := config.GetRuntimeScheme()
	expectedNamespace := "multicluster-global-hub"

	objs := []runtime.Object{
		// in the operator namespace: must not be warned about
		&globalhubv1alpha4.MulticlusterGlobalHub{
			ObjectMeta: metav1.ObjectMeta{Name: "multiclusterglobalhub", Namespace: expectedNamespace},
		},
		&globalhubv1alpha1.MulticlusterGlobalHubAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "multiclusterglobalhubagent", Namespace: expectedNamespace},
		},
		// outside the operator namespace: must be warned about
		&globalhubv1alpha4.MulticlusterGlobalHub{
			ObjectMeta: metav1.ObjectMeta{Name: "rogue-mgh", Namespace: "tenant-namespace"},
		},
		&globalhubv1alpha1.MulticlusterGlobalHubAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "rogue-mgha", Namespace: "tenant-namespace"},
		},
		&migrationv1alpha1.ManagedClusterMigration{
			ObjectMeta: metav1.ObjectMeta{Name: "rogue-mcm", Namespace: "other-tenant-namespace"},
		},
	}

	core, logs := observer.New(zapcore.InfoLevel)
	originalLog := setupLog
	setupLog = zap.New(core).Sugar()
	defer func() { setupLog = originalLog }()

	c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
	warnMisplacedResources(context.Background(), c, expectedNamespace)

	entries := logs.TakeAll()
	if len(entries) != 3 {
		t.Fatalf("expected 3 misplaced-resource logs, got %d: %v", len(entries), entries)
	}
	// collect the structured kind/name pairs of the misplaced-resource logs
	reported := map[string]string{}
	for _, entry := range entries {
		if entry.Message != "misplaced global hub resource, it is ignored by the operator" {
			t.Errorf("expected the constant misplaced-resource message, got %q", entry.Message)
		}
		fields := entry.ContextMap()
		if fields["expectedNamespace"] != expectedNamespace {
			t.Errorf("expected the expectedNamespace field %q, got %v", expectedNamespace, fields)
		}
		kind, _ := fields["kind"].(string)
		name, _ := fields["name"].(string)
		reported[kind] = name
		// only out-of-namespace objects may be reported
		if fields["namespace"] == expectedNamespace {
			t.Errorf("unexpected log for an object already in the operator namespace: %v", fields)
		}
	}
	expectedReports := map[string]string{
		"MulticlusterGlobalHub":      "rogue-mgh",
		"MulticlusterGlobalHubAgent": "rogue-mgha",
		"ManagedClusterMigration":    "rogue-mcm",
	}
	for kind, name := range expectedReports {
		if reported[kind] != name {
			t.Errorf("expected a misplaced-resource log for %s/%s, got %v", kind, name, reported)
		}
	}
	// the in-place objects must never be reported
	for _, name := range []string{"multiclusterglobalhub", "multiclusterglobalhubagent"} {
		if reported["MulticlusterGlobalHub"] == name || reported["MulticlusterGlobalHubAgent"] == name {
			t.Errorf("unexpected misplaced-resource log for the in-place object %q", name)
		}
	}
}

func TestWarnMisplacedResources_ListError(t *testing.T) {
	scheme := config.GetRuntimeScheme()

	core, logs := observer.New(zapcore.InfoLevel)
	originalLog := setupLog
	setupLog = zap.New(core).Sugar()
	defer func() { setupLog = originalLog }()

	// a reader whose List always fails: the failure is logged and startup continues
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch,
				list client.ObjectList, opts ...client.ListOption,
			) error {
				return fmt.Errorf("list failed")
			},
		}).Build()

	warnMisplacedResources(context.Background(), c, "multicluster-global-hub")

	entries := logs.TakeAll()
	if len(entries) != 3 {
		t.Fatalf("expected one list-failure log per kind, got %d: %v", len(entries), entries)
	}
	expectedKinds := map[string]bool{
		"MulticlusterGlobalHub":      false,
		"MulticlusterGlobalHubAgent": false,
		"ManagedClusterMigration":    false,
	}
	for _, entry := range entries {
		if entry.Message != "failed to list global hub resources" {
			t.Errorf("expected the constant list-failure message, got %q", entry.Message)
		}
		fields := entry.ContextMap()
		kind, _ := fields["kind"].(string)
		if _, ok := expectedKinds[kind]; !ok {
			t.Errorf("unexpected kind in the list-failure log: %v", fields)
			continue
		}
		expectedKinds[kind] = true
		if fields["error"] == nil {
			t.Errorf("expected an error field in the list-failure log, got %v", fields)
		}
	}
	for kind, seen := range expectedKinds {
		if !seen {
			t.Errorf("expected a list-failure log for kind %s", kind)
		}
	}
}
