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
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/stolostron/multicluster-global-hub/operator/pkg/renderer"
)

// renderMutatingWebhookConfiguration renders the embedded webhook manifests the way
// WebhookReconciler.Reconcile does and returns the typed MutatingWebhookConfiguration.
func renderMutatingWebhookConfiguration(t *testing.T) *admissionregistrationv1.MutatingWebhookConfiguration {
	t.Helper()

	hohRenderer := renderer.NewHoHRenderer(fs)
	webhookObjects, err := hohRenderer.Render("manifests", "", func(profile string) (interface{}, error) {
		return WebhookVariables{
			Namespace: "multicluster-global-hub",
		}, nil
	})
	if err != nil {
		t.Fatalf("failed to render the webhook objects: %v", err)
	}

	for _, obj := range webhookObjects {
		if obj.GetKind() != "MutatingWebhookConfiguration" {
			continue
		}
		mutatingWebhookConfiguration := &admissionregistrationv1.MutatingWebhookConfiguration{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, mutatingWebhookConfiguration); err != nil {
			t.Fatalf("failed to convert the rendered MutatingWebhookConfiguration: %v", err)
		}
		return mutatingWebhookConfiguration
	}
	t.Fatalf("no MutatingWebhookConfiguration was rendered from the embedded manifests")
	return nil
}

func findMutatingWebhook(webhooks []admissionregistrationv1.MutatingWebhook,
	name string,
) *admissionregistrationv1.MutatingWebhook {
	for i := range webhooks {
		if webhooks[i].Name == name {
			return &webhooks[i]
		}
	}
	return nil
}

func TestRenderedGuardWebhook(t *testing.T) {
	mutatingWebhookConfiguration := renderMutatingWebhookConfiguration(t)

	const (
		guardName = "guard.global-hub.open-cluster-management.io"
		existName = "global-hub.open-cluster-management.io"
	)

	guardWebhook := findMutatingWebhook(mutatingWebhookConfiguration.Webhooks, guardName)
	if guardWebhook == nil {
		t.Fatalf("expected a %q entry in the rendered MutatingWebhookConfiguration, got %v",
			guardName, mutatingWebhookConfiguration.Webhooks)
	}
	existWebhook := findMutatingWebhook(mutatingWebhookConfiguration.Webhooks, existName)
	if existWebhook == nil {
		t.Fatalf("expected the pre-existing %q entry in the rendered MutatingWebhookConfiguration",
			existName)
	}

	// guard entry: failure policy, match policy, side effects, admission review versions
	if guardWebhook.FailurePolicy == nil || *guardWebhook.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("expected the guard entry failurePolicy to be Fail, got %v", guardWebhook.FailurePolicy)
	}
	if guardWebhook.MatchPolicy == nil || *guardWebhook.MatchPolicy != admissionregistrationv1.Equivalent {
		t.Errorf("expected the guard entry matchPolicy to be Equivalent, got %v", guardWebhook.MatchPolicy)
	}
	if guardWebhook.SideEffects == nil || *guardWebhook.SideEffects != admissionregistrationv1.SideEffectClassNone {
		t.Errorf("expected the guard entry sideEffects to be None, got %v", guardWebhook.SideEffects)
	}
	foundV1 := false
	for _, version := range guardWebhook.AdmissionReviewVersions {
		if version == "v1" {
			foundV1 = true
		}
	}
	if !foundV1 {
		t.Errorf("expected the guard entry admissionReviewVersions to contain v1, got %v",
			guardWebhook.AdmissionReviewVersions)
	}

	// guard entry: exactly two CREATE-only, namespaced rules with apiVersions ["*"]
	if len(guardWebhook.Rules) != 2 {
		t.Fatalf("expected the guard entry to have exactly 2 rules, got %d", len(guardWebhook.Rules))
	}
	for i, rule := range guardWebhook.Rules {
		if len(rule.Operations) != 1 || rule.Operations[0] != admissionregistrationv1.Create {
			t.Errorf("expected rule %d of the guard entry to be CREATE only, got %v", i, rule.Operations)
		}
		if rule.Scope == nil || *rule.Scope != admissionregistrationv1.NamespacedScope {
			t.Errorf("expected rule %d of the guard entry to be namespaced, got %v", i, rule.Scope)
		}
		if len(rule.APIVersions) != 1 || rule.APIVersions[0] != "*" {
			t.Errorf("expected rule %d of the guard entry to have apiVersions [\"*\"], got %v", i, rule.APIVersions)
		}
	}

	// rule 1: the operator singleton resources
	rule1 := guardWebhook.Rules[0]
	if len(rule1.APIGroups) != 1 || rule1.APIGroups[0] != "operator.open-cluster-management.io" {
		t.Errorf("expected the first guard rule group to be operator.open-cluster-management.io, got %v",
			rule1.APIGroups)
	}
	if len(rule1.Resources) != 2 ||
		rule1.Resources[0] != "multiclusterglobalhubs" ||
		rule1.Resources[1] != "multiclusterglobalhubagents" {
		t.Errorf("expected the first guard rule resources to be exactly "+
			"[multiclusterglobalhubs multiclusterglobalhubagents], got %v", rule1.Resources)
	}

	// rule 2: the migration resource
	rule2 := guardWebhook.Rules[1]
	if len(rule2.APIGroups) != 1 || rule2.APIGroups[0] != "global-hub.open-cluster-management.io" {
		t.Errorf("expected the second guard rule group to be global-hub.open-cluster-management.io, got %v",
			rule2.APIGroups)
	}
	if len(rule2.Resources) != 1 || rule2.Resources[0] != "managedclustermigrations" {
		t.Errorf("expected the second guard rule resources to be exactly [managedclustermigrations], got %v",
			rule2.Resources)
	}

	// the guard entry shares the /mutating path of the pre-existing entry:
	// that is what makes an operator rollback fail open instead of rejecting requests
	if guardWebhook.ClientConfig.Service == nil || guardWebhook.ClientConfig.Service.Path == nil ||
		*guardWebhook.ClientConfig.Service.Path != "/mutating" {
		t.Errorf("expected the guard entry service path to be /mutating, got %v", guardWebhook.ClientConfig.Service)
	}
	if existWebhook.ClientConfig.Service == nil || existWebhook.ClientConfig.Service.Path == nil {
		t.Fatalf("expected the pre-existing entry to have a service path")
	}
	if *guardWebhook.ClientConfig.Service.Path != *existWebhook.ClientConfig.Service.Path {
		t.Errorf("expected the guard entry path %q to equal the pre-existing entry path %q",
			*guardWebhook.ClientConfig.Service.Path, *existWebhook.ClientConfig.Service.Path)
	}

	// the guard entry points at the Service in the rendered operator namespace
	if guardWebhook.ClientConfig.Service.Namespace != "multicluster-global-hub" {
		t.Errorf("expected the guard entry service namespace to be the rendered namespace "+
			"multicluster-global-hub, got %q", guardWebhook.ClientConfig.Service.Namespace)
	}

	// the pre-existing entry keeps its managedclusters and klusterletaddonconfigs rules
	if len(existWebhook.Rules) != 2 {
		t.Fatalf("expected the pre-existing entry to keep its 2 rules, got %d", len(existWebhook.Rules))
	}
	rulesByGroup := map[string][]admissionregistrationv1.Rule{}
	for _, rule := range existWebhook.Rules {
		for _, group := range rule.APIGroups {
			rulesByGroup[group] = append(rulesByGroup[group], rule.Rule)
		}
	}
	if len(rulesByGroup["agent.open-cluster-management.io"]) != 1 ||
		len(rulesByGroup["agent.open-cluster-management.io"][0].Resources) != 1 ||
		rulesByGroup["agent.open-cluster-management.io"][0].Resources[0] != "klusterletaddonconfigs" {
		t.Errorf("expected the pre-existing entry to keep the klusterletaddonconfigs rule, got %v",
			existWebhook.Rules)
	}
	if len(rulesByGroup["cluster.open-cluster-management.io"]) != 1 ||
		len(rulesByGroup["cluster.open-cluster-management.io"][0].Resources) != 1 ||
		rulesByGroup["cluster.open-cluster-management.io"][0].Resources[0] != "managedclusters" {
		t.Errorf("expected the pre-existing entry to keep the managedclusters rule, got %v",
			existWebhook.Rules)
	}
}
