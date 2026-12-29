package networkpolicy

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	nputils "github.com/stolostron/multicluster-global-hub/operator/pkg/networkpolicy"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/renderer"
)

func TestRenderOperatorNetworkPolicy_BYOWithCIDRs(t *testing.T) {
	npRenderer := renderer.NewHoHRenderer(fs)
	values := nputils.BaselineManifestValues{
		Namespace:             "multicluster-global-hub",
		PostgresName:          "multicluster-global-hub-postgresql",
		BYOPostgres:           true,
		ExternalPostgresCIDRs: []string{"172.30.5.56/32", "10.131.1.85/32"},
		BYOKafka:              true,
		ExternalKafkaCIDRs:    []string{"172.30.85.220/32"},
		APIServerCIDRs:        []string{"10.96.0.1/32"},
	}
	objects, err := npRenderer.Render("manifests", "", func(profile string) (interface{}, error) {
		return values, nil
	})
	require.NoError(t, err, "render operator networkpolicy manifests")

	yamlText := renderedOperatorNetworkPolicyYAML(t, objects)
	assert.Contains(t, yamlText, "cidr: 172.30.5.56/32", "expected BYO postgres ipBlock")
	assert.Contains(t, yamlText, "cidr: 172.30.85.220/32", "expected BYO kafka ipBlock")
	assert.NotContains(t, yamlText, "cnpg.io/cluster", "CNPG fallback should not render when postgres CIDRs resolve")
	assert.NotContains(t, yamlText, "namespaceSelector: {}", "Strimzi fallback should not render when kafka CIDRs resolve")
}

func TestRenderOperatorNetworkPolicy_BYOFallbackSelectors(t *testing.T) {
	npRenderer := renderer.NewHoHRenderer(fs)
	values := nputils.BaselineManifestValues{
		Namespace:    "multicluster-global-hub",
		PostgresName: "multicluster-global-hub-postgresql",
		BYOPostgres:  true,
		BYOKafka:     true,
	}
	objects, err := npRenderer.Render("manifests", "", func(profile string) (interface{}, error) {
		return values, nil
	})
	require.NoError(t, err, "render operator networkpolicy manifests")

	yamlText := renderedOperatorNetworkPolicyYAML(t, objects)
	assert.Contains(t, yamlText, "cnpg.io/cluster", "expected CNPG pod selector fallback")
	assert.Contains(t, yamlText, "postgres-operator.crunchydata.com/cluster", "expected Crunchy pod selector fallback")
	assert.Contains(t, yamlText, "strimzi.io/cluster: kafka", "expected Strimzi pod selector fallback")
	assert.NotContains(t, yamlText, "ipBlock:", "ipBlock rules should not render without resolved CIDRs")
}

func TestRenderOperatorNetworkPolicy_BuiltInOnly(t *testing.T) {
	npRenderer := renderer.NewHoHRenderer(fs)
	values := nputils.BaselineManifestValues{
		Namespace:    "multicluster-global-hub",
		PostgresName: "multicluster-global-hub-postgresql",
	}
	objects, err := npRenderer.Render("manifests", "", func(profile string) (interface{}, error) {
		return values, nil
	})
	require.NoError(t, err, "render operator networkpolicy manifests")

	yamlText := renderedOperatorNetworkPolicyYAML(t, objects)
	assert.Contains(t, yamlText, "name: multicluster-global-hub-postgresql", "expected in-hub postgres selector")
	assert.NotContains(t, yamlText, "cnpg.io/cluster", "BYO postgres rules should not render")
	assert.NotContains(t, yamlText, "namespaceSelector: {}", "BYO kafka rules should not render")
}

func renderedOperatorNetworkPolicyYAML(t *testing.T, objects []*unstructured.Unstructured) string {
	t.Helper()
	var b strings.Builder
	for _, obj := range objects {
		if obj.GetKind() != "NetworkPolicy" || obj.GetName() != NetworkPolicyOperator {
			continue
		}
		data, err := yaml.Marshal(obj.Object)
		require.NoError(t, err, "marshal rendered networkpolicy")
		b.Write(data)
	}
	return b.String()
}

func TestRenderCrunchyPostgresNetworkPolicy(t *testing.T) {
	npRenderer := renderer.NewHoHRenderer(fs)
	values := nputils.BaselineManifestValues{
		Namespace:          "multicluster-global-hub",
		PostgresName:       "multicluster-global-hub-postgresql",
		CrunchyClusterName: "postgres",
	}
	objects, err := npRenderer.Render("manifests", "", func(profile string) (interface{}, error) {
		return values, nil
	})
	require.NoError(t, err)

	var crunchy *unstructured.Unstructured
	for _, obj := range objects {
		if obj.GetKind() == "NetworkPolicy" && obj.GetName() == NetworkPolicyCrunchyPostgres {
			crunchy = obj
		}
	}
	require.NotNil(t, crunchy, "crunchy networkpolicy should render")
	assert.Equal(t, "global-hub-operator", crunchy.GetLabels()[networkPolicyManagedByLabel])

	np := &networkingv1.NetworkPolicy{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(crunchy.Object, np))
	clusterLabel := map[string]string{"postgres-operator.crunchydata.com/cluster": "postgres"}
	assert.Equal(t, clusterLabel, np.Spec.PodSelector.MatchLabels)
	assert.ElementsMatch(t, []networkingv1.PolicyType{
		networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress,
	}, np.Spec.PolicyTypes)

	require.Len(t, np.Spec.Ingress, 3)
	// same-cluster: replication 5432, Patroni 8008, pgBackRest 8432
	assert.Equal(t, []int32{5432, 8008, 8432}, portNumbers(np.Spec.Ingress[0].Ports))
	require.Len(t, np.Spec.Ingress[0].From, 1)
	assert.Equal(t, clusterLabel, np.Spec.Ingress[0].From[0].PodSelector.MatchLabels)
	// clients on 5432 from anywhere
	assert.Empty(t, np.Spec.Ingress[1].From)
	require.Len(t, np.Spec.Ingress[1].Ports, 1)
	assert.Equal(t, int32(5432), np.Spec.Ingress[1].Ports[0].Port.IntVal)
	// exporter from openshift-monitoring
	require.Len(t, np.Spec.Ingress[2].From, 1)
	assert.Equal(t, "openshift-monitoring",
		np.Spec.Ingress[2].From[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"])
	assert.Equal(t, int32(9187), np.Spec.Ingress[2].Ports[0].Port.IntVal)

	require.Len(t, np.Spec.Egress, 2)
	assert.Equal(t, []int32{5432, 8008, 8432}, portNumbers(np.Spec.Egress[0].Ports))
	assert.Equal(t, clusterLabel, np.Spec.Egress[0].To[0].PodSelector.MatchLabels)
	assert.Empty(t, np.Spec.Egress[1].To)
	assert.Equal(t, int32(443), np.Spec.Egress[1].Ports[0].Port.IntVal)

	yamlText := renderedOperatorNetworkPolicyYAML(t, objects)
	assert.Contains(t, yamlText, "postgres-operator.crunchydata.com/cluster: postgres",
		"operator policy should allow egress to crunchy postgres")
}

func TestRenderOperatorNetworkPolicy_NoCrunchyPeerWhenNameEmpty(t *testing.T) {
	npRenderer := renderer.NewHoHRenderer(fs)
	values := nputils.BaselineManifestValues{
		Namespace:    "multicluster-global-hub",
		PostgresName: "multicluster-global-hub-postgresql",
	}
	objects, err := npRenderer.Render("manifests", "", func(profile string) (interface{}, error) {
		return values, nil
	})
	require.NoError(t, err)
	yamlText := renderedOperatorNetworkPolicyYAML(t, objects)
	assert.NotContains(t, yamlText, "postgres-operator.crunchydata.com/cluster")
}

func portNumbers(ports []networkingv1.NetworkPolicyPort) []int32 {
	out := make([]int32, 0, len(ports))
	for _, p := range ports {
		out = append(out, p.Port.IntVal)
	}
	return out
}
