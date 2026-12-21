// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package utils

import (
	"context"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestValidatingAdmissionPolicySupportedForVersion(t *testing.T) {
	for version, want := range map[string]bool{
		"v1.30.0":         true,
		"v1.31.6+abc1234": true,
		"1.32.1":          true,
		"v1.29.9":         false,
		"":                false,
		"not-a-version":   false,
	} {
		if got := ValidatingAdmissionPolicySupportedForVersion(version); got != want {
			t.Errorf("ValidatingAdmissionPolicySupportedForVersion(%q) = %v, want %v", version, got, want)
		}
	}
}

func TestValidatingAdmissionPolicySupported(t *testing.T) {
	dc := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}
	if ValidatingAdmissionPolicySupported(dc) {
		t.Fatal("reported support without the API group")
	}
	dc.Resources = []*metav1.APIResourceList{{
		GroupVersion: "admissionregistration.k8s.io/v1",
		APIResources: []metav1.APIResource{{Name: "validatingwebhookconfigurations"}, {Name: "validatingadmissionpolicies"}},
	}}
	if ValidatingAdmissionPolicySupported(dc) {
		t.Fatal("reported support without the binding resource")
	}
	dc.Resources[0].APIResources = append(
		dc.Resources[0].APIResources,
		metav1.APIResource{Name: "validatingadmissionpolicybindings"},
	)
	if !ValidatingAdmissionPolicySupported(dc) {
		t.Fatal("missed a served ValidatingAdmissionPolicy API")
	}
}

func TestDeleteResourcesWithLabelsToleratesMissingAdmissionPolicyKinds(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := admissionregistrationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	configMapChecked := false
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		DeleteAllOf: func(
			ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.DeleteAllOfOption,
		) error {
			switch obj.(type) {
			case *admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
				// Simulate a Kubernetes < 1.30 apiserver, which does not serve these kinds.
				return &meta.NoKindMatchError{GroupKind: schema.GroupKind{
					Group: "admissionregistration.k8s.io", Kind: obj.GetObjectKind().GroupVersionKind().Kind,
				}}
			case *corev1.ConfigMap:
				configMapChecked = true
			}
			return inner.DeleteAllOf(ctx, obj, opts...)
		},
	}).Build()
	err := DeleteResourcesWithLabels(
		context.Background(),
		c,
		"ns",
		map[string]string{"component": "agent"},
		[]client.Object{
			&admissionregistrationv1.ValidatingAdmissionPolicy{},
			&admissionregistrationv1.ValidatingAdmissionPolicyBinding{},
			&corev1.ConfigMap{},
		},
	)
	if err != nil {
		t.Fatalf("prune failed on an API server without ValidatingAdmissionPolicy: %v", err)
	}
	if !configMapChecked {
		t.Fatal("prune stopped at the unsupported kind instead of continuing")
	}
}
