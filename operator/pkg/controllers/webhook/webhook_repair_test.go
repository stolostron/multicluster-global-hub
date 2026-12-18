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
	"context"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const webhookConfigurationName = "multicluster-global-hub-mutating"

// newRepairScheme returns a scheme with the admissionregistration types registered,
// enough for the fake client to serve MutatingWebhookConfiguration objects.
func newRepairScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := admissionregistrationv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register the admissionregistration types: %v", err)
	}
	return scheme
}

// toUnstructured converts a typed object into the unstructured form the renderer
// produces, with the TypeMeta the converter needs.
func toUnstructured(t *testing.T, obj runtime.Object) *unstructured.Unstructured {
	t.Helper()
	objMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		t.Fatalf("failed to convert the object to unstructured: %v", err)
	}
	return &unstructured.Unstructured{Object: objMap}
}

func guardSelector() *metav1.LabelSelector {
	return &metav1.LabelSelector{
		MatchLabels: map[string]string{"tenant": "excluded"},
	}
}

func TestClearUnexpectedWebhookSelectors(t *testing.T) {
	scheme := newRepairScheme(t)
	ctx := context.Background()

	t.Run("clears the selectors of the guard entry and keeps the caBundle", func(t *testing.T) {
		desired := mutatingWebhookConfiguration(twoWebhooks(), nil)
		desired.TypeMeta = metav1.TypeMeta{
			APIVersion: "admissionregistration.k8s.io/v1",
			Kind:       "MutatingWebhookConfiguration",
		}

		live := mutatingWebhookConfiguration(twoWebhooks(), nil)
		live.TypeMeta = metav1.TypeMeta{
			APIVersion: "admissionregistration.k8s.io/v1",
			Kind:       "MutatingWebhookConfiguration",
		}
		// the shared helper sets a namespace, but the object is cluster-scoped and
		// the fake tracker stores objects under their metadata namespace
		live.Namespace = ""
		// the shared helper sets a namespace, but the object is cluster-scoped and
		// the fake tracker stores objects under their metadata namespace
		live.Namespace = ""
		caBundle := []byte("Zm9vYmFy")
		for i := range live.Webhooks {
			// the service-ca controller writes the caBundle into every entry
			live.Webhooks[i].ClientConfig.CABundle = caBundle
		}
		// a drifted guard entry carries selectors that exclude tenant namespaces
		live.Webhooks[1].NamespaceSelector = guardSelector()
		live.Webhooks[1].ObjectSelector = guardSelector()

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).Build()
		r := &WebhookReconciler{c: c}

		if err := r.clearUnexpectedWebhookSelectors(ctx, toUnstructured(t, desired)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		found := &admissionregistrationv1.MutatingWebhookConfiguration{}
		if err := c.Get(ctx, types.NamespacedName{Name: webhookConfigurationName}, found); err != nil {
			t.Fatalf("failed to get the repaired configuration: %v", err)
		}
		guardWebhook := findMutatingWebhook(found.Webhooks, "guard.global-hub.open-cluster-management.io")
		if guardWebhook == nil {
			t.Fatalf("the guard entry must still exist after the repair")
		}
		if guardWebhook.NamespaceSelector != nil {
			t.Errorf("the namespaceSelector of the guard entry must be cleared, got %v",
				guardWebhook.NamespaceSelector)
		}
		if guardWebhook.ObjectSelector != nil {
			t.Errorf("the objectSelector of the guard entry must be cleared, got %v",
				guardWebhook.ObjectSelector)
		}
		for i := range found.Webhooks {
			if string(found.Webhooks[i].ClientConfig.CABundle) != string(caBundle) {
				t.Errorf("the caBundle of the entry %s must not be touched, got %q",
					found.Webhooks[i].Name, found.Webhooks[i].ClientConfig.CABundle)
			}
		}
	})

	t.Run("issues no update when the selectors are already nil", func(t *testing.T) {
		desired := mutatingWebhookConfiguration(twoWebhooks(), nil)
		desired.TypeMeta = metav1.TypeMeta{
			APIVersion: "admissionregistration.k8s.io/v1",
			Kind:       "MutatingWebhookConfiguration",
		}

		live := mutatingWebhookConfiguration(twoWebhooks(), nil)
		live.TypeMeta = metav1.TypeMeta{
			APIVersion: "admissionregistration.k8s.io/v1",
			Kind:       "MutatingWebhookConfiguration",
		}
		// the shared helper sets a namespace, but the object is cluster-scoped and
		// the fake tracker stores objects under their metadata namespace
		live.Namespace = ""

		updates := 0
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, cl client.WithWatch,
					obj client.Object, opts ...client.UpdateOption,
				) error {
					updates++
					return nil
				},
			}).Build()
		r := &WebhookReconciler{c: c}

		if err := r.clearUnexpectedWebhookSelectors(ctx, toUnstructured(t, desired)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if updates != 0 {
			t.Errorf("no update must be issued when nothing needs repairing, got %d updates", updates)
		}
	})

	t.Run("returns no error when the live configuration is absent", func(t *testing.T) {
		desired := mutatingWebhookConfiguration(twoWebhooks(), nil)
		desired.TypeMeta = metav1.TypeMeta{
			APIVersion: "admissionregistration.k8s.io/v1",
			Kind:       "MutatingWebhookConfiguration",
		}

		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		r := &WebhookReconciler{c: c}

		if err := r.clearUnexpectedWebhookSelectors(ctx, toUnstructured(t, desired)); err != nil {
			t.Errorf("an absent live configuration is not an error, the deploy will create it, got %v", err)
		}
	})

	t.Run("keeps a selector the rendered manifest legitimately sets", func(t *testing.T) {
		desired := mutatingWebhookConfiguration(twoWebhooks(), nil)
		desired.TypeMeta = metav1.TypeMeta{
			APIVersion: "admissionregistration.k8s.io/v1",
			Kind:       "MutatingWebhookConfiguration",
		}
		// a future manifest that legitimately needs a selector on the guard entry
		desired.Webhooks[1].NamespaceSelector = guardSelector()

		live := mutatingWebhookConfiguration(twoWebhooks(), nil)
		live.TypeMeta = metav1.TypeMeta{
			APIVersion: "admissionregistration.k8s.io/v1",
			Kind:       "MutatingWebhookConfiguration",
		}
		// the shared helper sets a namespace, but the object is cluster-scoped and
		// the fake tracker stores objects under their metadata namespace
		live.Namespace = ""
		live.Webhooks[1].NamespaceSelector = guardSelector()

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).Build()
		r := &WebhookReconciler{c: c}

		if err := r.clearUnexpectedWebhookSelectors(ctx, toUnstructured(t, desired)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		found := &admissionregistrationv1.MutatingWebhookConfiguration{}
		if err := c.Get(ctx, types.NamespacedName{Name: webhookConfigurationName}, found); err != nil {
			t.Fatalf("failed to get the configuration: %v", err)
		}
		guardWebhook := findMutatingWebhook(found.Webhooks, "guard.global-hub.open-cluster-management.io")
		if guardWebhook == nil || guardWebhook.NamespaceSelector == nil {
			t.Errorf("a selector the rendered manifest sets must be left alone, got %v",
				guardWebhook.NamespaceSelector)
		}
	})

	t.Run("ignores live entries the rendered manifest does not know", func(t *testing.T) {
		desired := mutatingWebhookConfiguration(twoWebhooks(), nil)
		desired.TypeMeta = metav1.TypeMeta{
			APIVersion: "admissionregistration.k8s.io/v1",
			Kind:       "MutatingWebhookConfiguration",
		}

		live := mutatingWebhookConfiguration(nil, nil)
		live.TypeMeta = metav1.TypeMeta{
			APIVersion: "admissionregistration.k8s.io/v1",
			Kind:       "MutatingWebhookConfiguration",
		}
		// the shared helper sets a namespace, but the object is cluster-scoped and
		// the fake tracker stores objects under their metadata namespace
		live.Namespace = ""
		live.Webhooks = []admissionregistrationv1.MutatingWebhook{
			{
				Name:              "unknown.open-cluster-management.io",
				NamespaceSelector: guardSelector(),
				ObjectSelector:    guardSelector(),
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).Build()
		r := &WebhookReconciler{c: c}

		if err := r.clearUnexpectedWebhookSelectors(ctx, toUnstructured(t, desired)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		found := &admissionregistrationv1.MutatingWebhookConfiguration{}
		if err := c.Get(ctx, types.NamespacedName{Name: webhookConfigurationName}, found); err != nil {
			t.Fatalf("failed to get the configuration: %v", err)
		}
		unknownWebhook := findMutatingWebhook(found.Webhooks, "unknown.open-cluster-management.io")
		if unknownWebhook == nil || unknownWebhook.NamespaceSelector == nil {
			t.Errorf("an entry the rendered manifest does not know must not be modified, got %v",
				unknownWebhook.NamespaceSelector)
		}
	})
}
