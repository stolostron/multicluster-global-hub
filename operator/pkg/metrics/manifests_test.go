/*
Copyright 2026.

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

package metrics

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/yaml"

	operatorconstants "github.com/stolostron/multicluster-global-hub/operator/pkg/constants"
)

const (
	servingCertSecretAnnotation = "service.beta.openshift.io/serving-cert-secret-name"
	metricsServingCertSecret    = "multicluster-global-hub-operator-metrics-certs"
)

func TestOperatorDefaultKustomizeScrapeManifests(t *testing.T) {
	defaultDir := filepath.Join("..", "..", "config", "default")
	k := krusty.MakeKustomizer(krusty.MakeDefaultOptions())
	resMap, err := k.Run(filesys.MakeFsOnDisk(), defaultDir)
	require.NoError(t, err, "kustomize build of operator/config/default must succeed")

	allYAML, err := resMap.AsYaml()
	require.NoError(t, err)
	assert.NotContains(t, string(allYAML), "kube-rbac-proxy",
		"rendered default manifests must not contain any kube-rbac-proxy references")

	var (
		ns              *corev1.Namespace
		deployment      *appsv1.Deployment
		metricsService  *corev1.Service
		operatorRole    *rbacv1.ClusterRole
		operatorBinding *rbacv1.ClusterRoleBinding
	)

	for _, res := range resMap.Resources() {
		raw, err := res.AsYAML()
		require.NoError(t, err)

		switch res.GetKind() {
		case "Namespace":
			if res.GetName() == "multicluster-global-hub" {
				obj := &corev1.Namespace{}
				require.NoError(t, yaml.Unmarshal(raw, obj))
				ns = obj
			}
		case "Deployment":
			if res.GetName() == "multicluster-global-hub-operator" {
				obj := &appsv1.Deployment{}
				require.NoError(t, yaml.Unmarshal(raw, obj))
				deployment = obj
			}
		case "Service":
			if res.GetName() == "multicluster-global-hub-operator-metrics-service" {
				obj := &corev1.Service{}
				require.NoError(t, yaml.Unmarshal(raw, obj))
				metricsService = obj
			}
		case "ServiceMonitor":
			t.Errorf("ServiceMonitor %q must not be rendered: the operator reconciles its ServiceMonitor "+
				"at runtime so the TLS server name matches the install namespace", res.GetName())
		case "ClusterRole":
			assert.False(t, strings.Contains(res.GetName(), "proxy-role"),
				"legacy proxy ClusterRole %q must not be rendered", res.GetName())
			assert.False(t, strings.Contains(res.GetName(), "metrics-reader"),
				"legacy metrics-reader ClusterRole %q must not be rendered", res.GetName())
			if res.GetName() == "multicluster-global-hub-operator-role" {
				obj := &rbacv1.ClusterRole{}
				require.NoError(t, yaml.Unmarshal(raw, obj))
				operatorRole = obj
			}
		case "ClusterRoleBinding":
			assert.False(t, strings.Contains(res.GetName(), "proxy-rolebinding"),
				"legacy proxy ClusterRoleBinding %q must not be rendered", res.GetName())
			if res.GetName() == "multicluster-global-hub-operator-rolebinding" {
				obj := &rbacv1.ClusterRoleBinding{}
				require.NoError(t, yaml.Unmarshal(raw, obj))
				operatorBinding = obj
			}
		}
	}

	// 1. Namespace carries OpenShift platform cluster-monitoring label.
	require.NotNil(t, ns, "expected multicluster-global-hub Namespace manifest")
	assert.Equal(t, operatorconstants.ClusterMonitoringLabelVal, ns.Labels[operatorconstants.ClusterMonitoringLabelKey])

	// 2. Deployment has ONLY the operator container (no kube-rbac-proxy sidecar),
	// exposes port 8443 named https, and mounts the service-ca metrics serving cert secret.
	require.NotNil(t, deployment, "expected multicluster-global-hub-operator Deployment")
	require.Len(t, deployment.Spec.Template.Spec.Containers, 1,
		"operator Deployment must have only the operator container (no kube-rbac-proxy sidecar)")
	operatorContainer := deployment.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "multicluster-global-hub-operator", operatorContainer.Name)
	assert.Contains(t, operatorContainer.Args, "--leader-election")
	assert.Contains(t, operatorContainer.Args, "--metrics-bind-address=:8443")
	assert.Contains(t, operatorContainer.Args, "--metrics-cert-dir="+DefaultMetricsCertDir)

	var foundHTTPSPort bool
	for _, p := range operatorContainer.Ports {
		if p.Name == "https" && p.ContainerPort == 8443 && p.Protocol == corev1.ProtocolTCP {
			foundHTTPSPort = true
		}
	}
	assert.True(t, foundHTTPSPort, "operator container must expose TCP port 8443 named https")

	var foundMetricsCertMount bool
	for _, vm := range operatorContainer.VolumeMounts {
		if vm.Name == "metrics-certs" && vm.MountPath == DefaultMetricsCertDir && vm.ReadOnly {
			foundMetricsCertMount = true
		}
	}
	assert.True(t, foundMetricsCertMount,
		"operator container must mount metrics-certs read-only at %s", DefaultMetricsCertDir)

	var metricsCertVolume *corev1.SecretVolumeSource
	for _, v := range deployment.Spec.Template.Spec.Volumes {
		if v.Name == "metrics-certs" && v.Secret != nil && v.Secret.SecretName == metricsServingCertSecret {
			metricsCertVolume = v.Secret
		}
	}
	require.NotNil(t, metricsCertVolume,
		"operator pod must declare metrics-certs volume backed by Secret %s", metricsServingCertSecret)
	// Both keys are projected explicitly, so a Secret without them fails the mount instead of
	// starting the operator without its serving pair.
	assert.Equal(t, []corev1.KeyToPath{
		{Key: DefaultMetricsCertName, Path: DefaultMetricsCertName},
		{Key: DefaultMetricsKeyName, Path: DefaultMetricsKeyName},
	}, metricsCertVolume.Items)
	if metricsCertVolume.Optional != nil {
		assert.False(t, *metricsCertVolume.Optional, "metrics-certs volume must not be optional")
	}

	// 3. Metrics Service is annotated for OpenShift service-ca, exposes port 8443 -> https,
	// and carries the label the runtime ServiceMonitor selects.
	require.NotNil(t, metricsService, "expected operator metrics Service")
	assert.Equal(t, "multicluster-global-hub", metricsService.Namespace)
	assert.Equal(t, metricsServingCertSecret, metricsService.Annotations[servingCertSecretAnnotation])
	assert.Equal(t, "multicluster-global-hub-operator", metricsService.Labels["name"])
	assert.Equal(t, "multicluster-global-hub-operator", metricsService.Spec.Selector["name"])
	require.Len(t, metricsService.Spec.Ports, 1)
	assert.Equal(t, "https", metricsService.Spec.Ports[0].Name)
	assert.Equal(t, int32(8443), metricsService.Spec.Ports[0].Port)
	assert.Equal(t, intstr.FromString("https"), metricsService.Spec.Ports[0].TargetPort)

	// 4. Operator ClusterRole + ClusterRoleBinding allow watching the client-CA ConfigMap
	// (kube-system/extension-apiserver-authentication).
	require.NotNil(t, operatorRole, "expected multicluster-global-hub-operator-role ClusterRole")
	var canWatchConfigMaps bool
	for _, rule := range operatorRole.Rules {
		if slices.Contains(rule.APIGroups, "") &&
			slices.Contains(rule.Resources, "configmaps") &&
			slices.Contains(rule.Verbs, "get") &&
			slices.Contains(rule.Verbs, "list") &&
			slices.Contains(rule.Verbs, "watch") {
			canWatchConfigMaps = true
			break
		}
	}
	assert.True(t, canWatchConfigMaps, "operator ClusterRole must allow get/list/watch on core configmaps")

	require.NotNil(t, operatorBinding, "expected multicluster-global-hub-operator-rolebinding ClusterRoleBinding")
	assert.Equal(t, "multicluster-global-hub-operator-role", operatorBinding.RoleRef.Name)
	require.Len(t, operatorBinding.Subjects, 1)
	assert.Equal(t, "multicluster-global-hub-operator", operatorBinding.Subjects[0].Name)
	assert.Equal(t, "multicluster-global-hub", operatorBinding.Subjects[0].Namespace)
}

func TestOperatorBundleManifestsKustomizeBuild(t *testing.T) {
	manifestsDir := filepath.Join("..", "..", "config", "manifests")
	k := krusty.MakeKustomizer(krusty.MakeDefaultOptions())
	resMap, err := k.Run(filesys.MakeFsOnDisk(), manifestsDir)
	require.NoError(t, err, "kustomize build of operator/config/manifests (bundle input) must succeed")

	allYAML, err := resMap.AsYaml()
	require.NoError(t, err)
	assert.NotContains(t, string(allYAML), "kube-rbac-proxy")
	for _, res := range resMap.Resources() {
		assert.NotEqual(t, "ServiceMonitor", res.GetKind(),
			"the bundle must not ship a ServiceMonitor with a namespace frozen at build time")
	}
}
