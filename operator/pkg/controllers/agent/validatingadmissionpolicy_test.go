// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package agent

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"text/template"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/stolostron/multicluster-global-hub/operator/pkg/renderer"
)

const agentPolicyName = "multicluster-global-hub-agent-klusterlet-work-only"

func renderedKinds(objs []*unstructured.Unstructured) map[string]*unstructured.Unstructured {
	kinds := map[string]*unstructured.Unstructured{}
	for _, obj := range objs {
		if strings.HasPrefix(obj.GetKind(), "ValidatingAdmissionPolicy") ||
			obj.GetName() == "multicluster-global-hub:agent-admission-policy-apply" {
			kinds[obj.GetKind()] = obj
		}
	}
	return kinds
}

func assertKlusterletOnlyPolicy(t *testing.T, kinds map[string]*unstructured.Unstructured, namespace string) {
	t.Helper()
	policy, ok := kinds["ValidatingAdmissionPolicy"]
	if !ok {
		t.Fatal("ValidatingAdmissionPolicy not rendered")
	}
	binding, ok := kinds["ValidatingAdmissionPolicyBinding"]
	if !ok {
		t.Fatal("ValidatingAdmissionPolicyBinding not rendered")
	}
	if policy.GetName() != agentPolicyName || binding.GetName() != agentPolicyName {
		t.Errorf("unexpected names %q / %q", policy.GetName(), binding.GetName())
	}
	if name, _, _ := unstructured.NestedString(binding.Object, "spec", "policyName"); name != agentPolicyName {
		t.Errorf("binding targets %q", name)
	}
	actions, _, _ := unstructured.NestedStringSlice(binding.Object, "spec", "validationActions")
	if len(actions) != 1 || actions[0] != "Deny" {
		t.Errorf("binding must deny, got %v", actions)
	}
	if fp, _, _ := unstructured.NestedString(policy.Object, "spec", "failurePolicy"); fp != "Fail" {
		t.Errorf("failurePolicy = %q, want Fail", fp)
	}
	conds, _, _ := unstructured.NestedSlice(policy.Object, "spec", "matchConditions")
	if len(conds) != 1 {
		t.Fatalf("expected one matchCondition, got %v", conds)
	}
	expr := conds[0].(map[string]interface{})["expression"].(string)
	want := `"system:serviceaccount:` + namespace + `:multicluster-global-hub-agent"`
	if !strings.Contains(expr, want) {
		t.Errorf("matchCondition %q does not scope to the agent ServiceAccount %s", expr, want)
	}
	rules, _, _ := unstructured.NestedSlice(policy.Object, "spec", "matchConstraints", "resourceRules")
	if len(rules) != 1 {
		t.Fatalf("expected one resource rule, got %v", rules)
	}
	rule := rules[0].(map[string]interface{})
	if ops := rule["operations"].([]interface{}); len(ops) != 1 || ops[0] != "UPDATE" {
		t.Errorf("operations = %v, want [UPDATE]", ops)
	}
	validations, _, _ := unstructured.NestedSlice(policy.Object, "spec", "validations")
	const wantExpression = `object.metadata.name == object.metadata.namespace + "-klusterlet"`
	if len(validations) != 1 || validations[0].(map[string]interface{})["expression"] != wantExpression {
		t.Errorf("unexpected validations %v", validations)
	}
}

func TestLocalAgentRendersKlusterletOnlyPolicyWhenSupported(t *testing.T) {
	for _, supported := range []bool{true, false} {
		objs, err := renderer.NewHoHRenderer(fs).Render("manifests", "", func(string) (interface{}, error) {
			return buildStandaloneAgentManifestTemplate(standaloneAgentRenderInput{
				src:          agentManifestSource{namespace: "gh-ns"},
				clusterName:  "local-cluster",
				vapSupported: supported,
			}), nil
		})
		if err != nil {
			t.Fatalf("render (supported=%v): %v", supported, err)
		}
		kinds := renderedKinds(objs)
		if !supported {
			if len(kinds) != 0 {
				t.Errorf("rendered admission policy objects without API support: %v", kinds)
			}
			continue
		}
		assertKlusterletOnlyPolicy(t, kinds, "gh-ns")
		for _, obj := range kinds {
			if obj.GetLabels()["component"] != agentName {
				t.Errorf("%s lacks the component label used to prune agent resources", obj.GetKind())
			}
		}
	}
}

func TestAddonAgentRendersKlusterletOnlyPolicyWhenSupported(t *testing.T) {
	path := "addon/manifests/templates/agent/multicluster-global-hub-agent-validatingadmissionpolicy.yaml"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := template.Must(template.New("vap").Parse(string(raw)))
	for _, supported := range []bool{true, false} {
		var out bytes.Buffer
		if err := tmpl.Execute(&out, map[string]interface{}{
			"ValidatingAdmissionPolicySupported": supported,
			"AddonInstallNamespace":              "addon-ns",
		}); err != nil {
			t.Fatal(err)
		}
		var objs []*unstructured.Unstructured
		decoder := yaml.NewYAMLOrJSONDecoder(&out, 4096)
		for {
			obj := &unstructured.Unstructured{}
			if err := decoder.Decode(&obj.Object); err != nil {
				break
			}
			if len(obj.Object) > 0 {
				objs = append(objs, obj)
			}
		}
		kinds := renderedKinds(objs)
		if !supported {
			if len(objs) != 0 {
				t.Errorf("rendered objects without API support: %v", objs)
			}
			continue
		}
		assertKlusterletOnlyPolicy(t, kinds, "addon-ns")
		role, ok := kinds["ClusterRole"]
		if !ok {
			t.Fatal("the work agent needs an aggregated ClusterRole to apply the policy")
		}
		if role.GetLabels()["open-cluster-management.io/aggregate-to-work"] != "true" {
			t.Error("ClusterRole is not aggregated to the work agent")
		}
		rules, _, _ := unstructured.NestedSlice(role.Object, "rules")
		for _, r := range rules {
			rule := r.(map[string]interface{})
			verbs := rule["verbs"].([]interface{})
			names, hasNames := rule["resourceNames"]
			for _, v := range verbs {
				if v != "create" && (!hasNames || len(names.([]interface{})) != 1 || names.([]interface{})[0] != agentPolicyName) {
					t.Errorf("verb %v is not limited to %s", v, agentPolicyName)
				}
			}
		}
	}
}
