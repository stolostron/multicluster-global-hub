package main

import (
	"context"
	"fmt"
	"strings"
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

	core, logs := observer.New(zapcore.WarnLevel)
	originalLog := setupLog
	setupLog = zap.New(core).Sugar()
	defer func() { setupLog = originalLog }()

	c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
	warnMisplacedResources(context.Background(), c, expectedNamespace)

	entries := logs.TakeAll()
	if len(entries) != 3 {
		t.Fatalf("expected 3 warnings, got %d: %v", len(entries), entries)
	}
	var warnings []string
	for _, entry := range entries {
		warnings = append(warnings, entry.Message)
		if !strings.Contains(entry.Message, expectedNamespace) {
			t.Errorf("expected warning to name the operator namespace %q, got %q",
				expectedNamespace, entry.Message)
		}
		if !strings.Contains(entry.Message, "tenant-namespace") {
			t.Errorf("expected warning to name the misplaced object namespace, got %q", entry.Message)
		}
	}
	joined := strings.Join(warnings, "\n")
	for _, misplaced := range []string{"rogue-mgh", "rogue-mgha", "rogue-mcm"} {
		if !strings.Contains(joined, misplaced) {
			t.Errorf("expected a warning for the misplaced object %q, got:\n%s", misplaced, joined)
		}
	}
	// the in-place objects must not be warned about
	for _, name := range []string{"multiclusterglobalhub", "multiclusterglobalhubagent"} {
		for _, warning := range warnings {
			if strings.Contains(warning, expectedNamespace+"/"+name) {
				t.Errorf("unexpected warning for the in-place object %q, got %q", name, warning)
			}
		}
	}
}

func TestWarnMisplacedResources_ListError(t *testing.T) {
	scheme := config.GetRuntimeScheme()

	core, logs := observer.New(zapcore.WarnLevel)
	originalLog := setupLog
	setupLog = zap.New(core).Sugar()
	defer func() { setupLog = originalLog }()

	// a reader whose List always fails: the failure is logged and startup continues
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch,
				list client.ObjectList, opts ...client.ListOption) error {
				return fmt.Errorf("list failed")
			},
		}).Build()

	warnMisplacedResources(context.Background(), c, "multicluster-global-hub")

	entries := logs.TakeAll()
	if len(entries) != 3 {
		t.Fatalf("expected one warning per kind, got %d: %v", len(entries), entries)
	}
	for _, entry := range entries {
		if !strings.Contains(entry.Message, "failed to list") {
			t.Errorf("expected a list failure warning, got %q", entry.Message)
		}
	}
}
