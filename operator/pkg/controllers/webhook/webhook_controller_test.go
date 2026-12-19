// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package webhook

import (
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/stolostron/multicluster-global-hub/operator/pkg/renderer"
)

const guardWebhookName = "namespace-guard.global-hub.open-cluster-management.io"

// renderWebhookConfiguration renders the embedded manifests exactly as Reconcile does and
// returns the MutatingWebhookConfiguration.
func renderWebhookConfiguration(t *testing.T, namespace string) *admissionregistrationv1.MutatingWebhookConfiguration {
	t.Helper()
	objects, err := renderer.NewHoHRenderer(fs).Render("manifests", "", func(string) (interface{}, error) {
		return WebhookVariables{Namespace: namespace}, nil
	})
	if err != nil {
		t.Fatalf("failed to render the webhook manifests: %v", err)
	}
	for _, obj := range objects {
		if obj.GetKind() != "MutatingWebhookConfiguration" {
			continue
		}
		mwc := &admissionregistrationv1.MutatingWebhookConfiguration{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, mwc); err != nil {
			t.Fatalf("failed to convert the rendered MutatingWebhookConfiguration: %v", err)
		}
		return mwc
	}
	t.Fatal("the rendered manifests contain no MutatingWebhookConfiguration")
	return nil
}

func TestRenderedNamespaceGuard(t *testing.T) {
	const ns = "multicluster-global-hub"
	mwc := renderWebhookConfiguration(t, ns)

	if len(mwc.Webhooks) != 2 {
		t.Fatalf("expected 2 webhook entries, got %d", len(mwc.Webhooks))
	}

	// the existing entry must be unchanged by the guard
	existing := mwc.Webhooks[0]
	if existing.Name != "global-hub.open-cluster-management.io" {
		t.Fatalf("expected the first entry to stay global-hub.open-cluster-management.io, got %q", existing.Name)
	}
	if existing.NamespaceSelector != nil {
		t.Fatalf("expected the existing entry to have no namespaceSelector, got %+v", existing.NamespaceSelector)
	}
	if len(existing.Rules) != 2 {
		t.Fatalf("expected the existing entry to keep its 2 rules, got %d", len(existing.Rules))
	}

	guard := mwc.Webhooks[1]
	if guard.Name != guardWebhookName {
		t.Fatalf("expected the second entry to be %q, got %q", guardWebhookName, guard.Name)
	}
	if guard.FailurePolicy == nil || *guard.FailurePolicy != admissionregistrationv1.Fail {
		t.Fatalf("expected the guard to fail closed, got %v", guard.FailurePolicy)
	}
	if guard.ClientConfig.Service == nil || guard.ClientConfig.Service.Namespace != ns ||
		guard.ClientConfig.Service.Path == nil || *guard.ClientConfig.Service.Path != "/mutating" {
		t.Fatalf("expected the guard to call /mutating on the webhook service in %q, got %+v", ns,
			guard.ClientConfig.Service)
	}

	// the operator namespace must be excluded, so supported creates never reach the webhook
	wantSelector := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key:      "kubernetes.io/metadata.name",
		Operator: metav1.LabelSelectorOpNotIn,
		Values:   []string{ns},
	}}}
	if guard.NamespaceSelector == nil || guard.NamespaceSelector.String() != wantSelector.String() {
		t.Fatalf("expected the guard namespaceSelector %v, got %v", wantSelector, guard.NamespaceSelector)
	}

	resources := map[string]bool{}
	for _, rule := range guard.Rules {
		if len(rule.Operations) != 1 || rule.Operations[0] != admissionregistrationv1.Create {
			t.Fatalf("expected guard rules to be CREATE only, got %v", rule.Operations)
		}
		for _, r := range rule.Resources {
			resources[r] = true
		}
	}
	for _, r := range []string{"multiclusterglobalhubs", "multiclusterglobalhubagents", "managedclustermigrations"} {
		if !resources[r] {
			t.Fatalf("expected the guard to cover %q, got %v", r, resources)
		}
	}
}

func TestWebhooksDrifted(t *testing.T) {
	type hooks = []admissionregistrationv1.MutatingWebhook
	base := func() hooks {
		return renderWebhookConfiguration(t, "multicluster-global-hub").Webhooks
	}
	ignore := admissionregistrationv1.Ignore

	cases := []struct {
		name   string
		mutate func(hooks) hooks
		want   bool
	}{
		{"identical", func(w hooks) hooks {
			return w
		}, false},
		{"caBundle only", func(w hooks) hooks {
			w[1].ClientConfig.CABundle = []byte("injected-by-service-ca")
			return w
		}, false},
		{"guard entry removed", func(w hooks) hooks {
			return w[:1]
		}, true},
		{"guard namespaceSelector removed", func(w hooks) hooks {
			w[1].NamespaceSelector = nil
			return w
		}, true},
		{"guard failurePolicy relaxed", func(w hooks) hooks {
			w[1].FailurePolicy = &ignore
			return w
		}, true},
		{"guard matchPolicy changed", func(w hooks) hooks {
			exact := admissionregistrationv1.Exact
			w[1].MatchPolicy = &exact
			return w
		}, true},
		{"guard sideEffects changed", func(w hooks) hooks {
			noneOnDryRun := admissionregistrationv1.SideEffectClassNoneOnDryRun
			w[1].SideEffects = &noneOnDryRun
			return w
		}, true},
		{"guard objectSelector added", func(w hooks) hooks {
			w[1].ObjectSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"skip": "true"}}
			return w
		}, true},
		{"guard rules changed", func(w hooks) hooks {
			w[1].Rules = w[1].Rules[:1]
			return w
		}, true},
		{"existing entry rules changed", func(w hooks) hooks {
			w[0].Rules = w[0].Rules[:1]
			return w
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := webhooksDrifted(base(), c.mutate(base())); got != c.want {
				t.Fatalf("webhooksDrifted() = %v, want %v", got, c.want)
			}
		})
	}
}
