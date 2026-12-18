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
	"context"
	"os"
	"path/filepath"
	"testing"

	promv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	operatorconstants "github.com/stolostron/multicluster-global-hub/operator/pkg/constants"
	"github.com/stolostron/multicluster-global-hub/pkg/constants"
)

const testRBACNamespace = "multicluster-global-hub"

func newMonitoringTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, rbacv1.AddToScheme(s))
	require.NoError(t, promv1.AddToScheme(s))
	require.NoError(t, apiextensionsv1.AddToScheme(s))
	return s
}

func newRBACTestClient(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	b := fake.NewClientBuilder().WithScheme(newMonitoringTestScheme(t)).WithObjects(objs...)
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	return b.Build()
}

func operatorNamespaceObj(namespace string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
}

func operatorDeploymentIn(namespace string) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: OperatorDeploymentName, Namespace: namespace, UID: types.UID("operator-deploy-uid"),
	}}
}

func operatorDeploymentObj() *appsv1.Deployment {
	return operatorDeploymentIn(testRBACNamespace)
}

// installedObjects returns the operator namespace and Deployment, as on a real install.
func installedObjects(namespace string) []client.Object {
	return []client.Object{operatorNamespaceObj(namespace), operatorDeploymentIn(namespace)}
}

func rbacKey() types.NamespacedName {
	return types.NamespacedName{Namespace: testRBACNamespace, Name: PrometheusDiscoveryRBACName}
}

func serviceMonitorKey(namespace string) types.NamespacedName {
	return types.NamespacedName{Namespace: namespace, Name: OperatorServiceMonitorName}
}

func getRBAC(t *testing.T, c client.Client) (*rbacv1.Role, *rbacv1.RoleBinding) {
	t.Helper()
	role := &rbacv1.Role{}
	require.NoError(t, c.Get(context.Background(), rbacKey(), role))
	rb := &rbacv1.RoleBinding{}
	require.NoError(t, c.Get(context.Background(), rbacKey(), rb))
	return role, rb
}

func getServiceMonitor(t *testing.T, c client.Client, namespace string) *promv1.ServiceMonitor {
	t.Helper()
	sm := &promv1.ServiceMonitor{}
	require.NoError(t, c.Get(context.Background(), serviceMonitorKey(namespace), sm))
	return sm
}

func assertNotFound(t *testing.T, c client.Client, key types.NamespacedName, obj client.Object) {
	t.Helper()
	err := c.Get(context.Background(), key, obj)
	require.True(t, apierrors.IsNotFound(err), "expected %T %s to be absent, got err=%v", obj, key, err)
}

func assertOwnedByOperatorDeployment(t *testing.T, obj metav1.Object) {
	t.Helper()
	refs := obj.GetOwnerReferences()
	require.Len(t, refs, 1)
	assert.Equal(t, "apps/v1", refs[0].APIVersion)
	assert.Equal(t, "Deployment", refs[0].Kind)
	assert.Equal(t, OperatorDeploymentName, refs[0].Name)
	assert.Equal(t, types.UID("operator-deploy-uid"), refs[0].UID)
	assert.Nil(t, refs[0].Controller)
}

func reconcileMonitoring(t *testing.T, c client.Client, namespace string, enabled bool) (reconcile.Result, error) {
	t.Helper()
	r := NewPlatformMonitoringReconciler(c, c, namespace, enabled)
	return r.Reconcile(context.Background(), r.request())
}

func TestPrometheusDiscoveryRBACContent(t *testing.T) {
	role := NewPrometheusDiscoveryRole(testRBACNamespace)
	assert.Equal(t, PrometheusDiscoveryRBACName, role.Name)
	assert.Equal(t, testRBACNamespace, role.Namespace)
	assert.Equal(t, constants.GHOperatorOwnerLabelVal, role.Labels[constants.GlobalHubOwnerLabelKey])
	assert.Equal(t, []rbacv1.PolicyRule{
		{
			APIGroups: []string{""},
			Resources: []string{"services", "endpoints", "pods"},
			Verbs:     []string{"get", "list", "watch"},
		},
		{
			APIGroups: []string{"discovery.k8s.io"},
			Resources: []string{"endpointslices"},
			Verbs:     []string{"get", "list", "watch"},
		},
	}, role.Rules)

	rb := NewPrometheusDiscoveryRoleBinding(testRBACNamespace)
	assert.Equal(t, PrometheusDiscoveryRBACName, rb.Name)
	assert.Equal(t, testRBACNamespace, rb.Namespace)
	assert.Equal(t, constants.GHOperatorOwnerLabelVal, rb.Labels[constants.GlobalHubOwnerLabelKey])
	assert.Equal(t, rbacv1.RoleRef{
		APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: PrometheusDiscoveryRBACName,
	}, rb.RoleRef)
	assert.Equal(t, []rbacv1.Subject{{
		Kind: "ServiceAccount", Name: "prometheus-k8s", Namespace: "openshift-monitoring",
	}}, rb.Subjects)
}

func TestOperatorServiceMonitorContent(t *testing.T) {
	for _, namespace := range []string{"multicluster-global-hub", "global-hub-custom"} {
		t.Run(namespace, func(t *testing.T) {
			sm := NewOperatorServiceMonitor(namespace)
			assert.Equal(t, OperatorServiceMonitorName, sm.Name)
			assert.Equal(t, namespace, sm.Namespace)
			assert.Equal(t, constants.GHOperatorOwnerLabelVal, sm.Labels[constants.GlobalHubOwnerLabelKey])
			assert.Equal(t, map[string]string{"name": "multicluster-global-hub-operator"}, sm.Spec.Selector.MatchLabels)
			assert.Equal(t, []string{namespace}, sm.Spec.NamespaceSelector.MatchNames)
			require.NotNil(t, sm.Spec.ScrapeClassName)
			assert.Equal(t, "tls-client-certificate-auth", *sm.Spec.ScrapeClassName)

			require.Len(t, sm.Spec.Endpoints, 1)
			ep := sm.Spec.Endpoints[0]
			assert.Equal(t, "/metrics", ep.Path)
			assert.Equal(t, "https", ep.Port)
			assert.Equal(t, "https", ep.Scheme)
			assert.Equal(t, promv1.Duration("60s"), ep.Interval)
			//nolint:staticcheck // assert deprecated field is unset
			assert.Empty(t, ep.BearerTokenFile, "tls-client-certificate-auth must not set bearerTokenFile")
			//nolint:staticcheck // assert deprecated field is unset
			assert.Nil(t, ep.BearerTokenSecret, "tls-client-certificate-auth must not set bearerTokenSecret")
			assert.Nil(t, ep.Authorization, "tls-client-certificate-auth must not set authorization")
			require.NotNil(t, ep.TLSConfig)
			require.NotNil(t, ep.TLSConfig.ServerName)
			assert.Equal(t, "multicluster-global-hub-operator-metrics-service."+namespace+".svc",
				*ep.TLSConfig.ServerName, "server name must match the service-ca cert in the install namespace")
			assert.Nil(t, ep.TLSConfig.InsecureSkipVerify, "server verification must stay enabled")
		})
	}
}

func TestPlatformMonitoringEnabled(t *testing.T) {
	ctx := context.Background()
	apiServerCRD := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: OpenShiftAPIServerCRDName},
	}
	noReads := &interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object,
		...client.GetOption,
	) error {
		t.Fatal("the cluster must not be queried when metrics are not served with client-cert auth")
		return nil
	}}

	t.Run("metrics disabled", func(t *testing.T) {
		enabled, err := PlatformMonitoringEnabled(ctx, newRBACTestClient(t, noReads, apiServerCRD), "0", false)
		require.NoError(t, err)
		assert.False(t, enabled)
	})
	t.Run("insecure loopback development mode", func(t *testing.T) {
		enabled, err := PlatformMonitoringEnabled(ctx, newRBACTestClient(t, noReads, apiServerCRD),
			"127.0.0.1:8443", true)
		require.NoError(t, err)
		assert.False(t, enabled)
	})
	t.Run("non-OpenShift cluster", func(t *testing.T) {
		enabled, err := PlatformMonitoringEnabled(ctx, newRBACTestClient(t, nil), ":8443", false)
		require.NoError(t, err)
		assert.False(t, enabled)
	})
	t.Run("OpenShift cluster", func(t *testing.T) {
		enabled, err := PlatformMonitoringEnabled(ctx, newRBACTestClient(t, nil, apiServerCRD), ":8443", false)
		require.NoError(t, err)
		assert.True(t, enabled)
	})
	t.Run("detection error", func(t *testing.T) {
		c := newRBACTestClient(t, &interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey,
			client.Object, ...client.GetOption,
		) error {
			return apierrors.NewServiceUnavailable("unavailable")
		}})
		_, err := PlatformMonitoringEnabled(ctx, c, ":8443", false)
		require.Error(t, err)
	})
}

func TestPlatformMonitoringReconcilerCreatesOwnedObjects(t *testing.T) {
	c := newRBACTestClient(t, nil, installedObjects(testRBACNamespace)...)
	res, err := reconcileMonitoring(t, c, testRBACNamespace, true)
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)

	role, rb := getRBAC(t, c)
	assert.Equal(t, NewPrometheusDiscoveryRole(testRBACNamespace).Rules, role.Rules)
	assert.Equal(t, NewPrometheusDiscoveryRoleBinding(testRBACNamespace).Subjects, rb.Subjects)
	assert.Equal(t, NewPrometheusDiscoveryRoleBinding(testRBACNamespace).RoleRef, rb.RoleRef)
	assertOwnedByOperatorDeployment(t, role)
	assertOwnedByOperatorDeployment(t, rb)

	sm := getServiceMonitor(t, c, testRBACNamespace)
	assert.Equal(t, NewOperatorServiceMonitor(testRBACNamespace).Spec, sm.Spec)
	assertOwnedByOperatorDeployment(t, sm)

	ns := &corev1.Namespace{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: testRBACNamespace}, ns))
	assert.Equal(t, operatorconstants.ClusterMonitoringLabelVal, ns.Labels[operatorconstants.ClusterMonitoringLabelKey])
}

func TestPlatformMonitoringReconcilerUsesInstallNamespace(t *testing.T) {
	const namespace = "global-hub-custom"
	c := newRBACTestClient(t, nil, installedObjects(namespace)...)
	_, err := reconcileMonitoring(t, c, namespace, true)
	require.NoError(t, err)

	sm := getServiceMonitor(t, c, namespace)
	require.NotNil(t, sm.Spec.Endpoints[0].TLSConfig.ServerName)
	assert.Equal(t, "multicluster-global-hub-operator-metrics-service.global-hub-custom.svc",
		*sm.Spec.Endpoints[0].TLSConfig.ServerName)
}

func TestPlatformMonitoringReconcilerWaitsForOperatorDeployment(t *testing.T) {
	ctx := context.Background()
	c := newRBACTestClient(t, nil, operatorNamespaceObj(testRBACNamespace))

	res, err := reconcileMonitoring(t, c, testRBACNamespace, true)
	require.NoError(t, err)
	assert.Equal(t, ownerRetryInterval, res.RequeueAfter, "must retry until the owner exists")
	assertNotFound(t, c, rbacKey(), &rbacv1.Role{})
	assertNotFound(t, c, rbacKey(), &rbacv1.RoleBinding{})
	assertNotFound(t, c, serviceMonitorKey(testRBACNamespace), &promv1.ServiceMonitor{})

	// Once the Deployment exists, the retried reconcile creates owned objects.
	require.NoError(t, c.Create(ctx, operatorDeploymentObj()))
	res, err = reconcileMonitoring(t, c, testRBACNamespace, true)
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	role, rb := getRBAC(t, c)
	assertOwnedByOperatorDeployment(t, role)
	assertOwnedByOperatorDeployment(t, rb)
	assertOwnedByOperatorDeployment(t, getServiceMonitor(t, c, testRBACNamespace))
}

// TestPlatformMonitoringReconcilerDuringTeardown covers uninstall with the namespace retained:
// the garbage collector has removed the owned objects while the terminating Deployment is
// still present, and the leader must not recreate them without an owner.
func TestPlatformMonitoringReconcilerDuringTeardown(t *testing.T) {
	ctx := context.Background()
	c := newRBACTestClient(t, nil, installedObjects(testRBACNamespace)...)
	_, err := reconcileMonitoring(t, c, testRBACNamespace, true)
	require.NoError(t, err)

	deploy := &appsv1.Deployment{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: testRBACNamespace, Name: OperatorDeploymentName},
		deploy))
	deploy.Finalizers = []string{"foregroundDeletion"}
	require.NoError(t, c.Update(ctx, deploy))
	require.NoError(t, c.Delete(ctx, deploy))
	role, rb := getRBAC(t, c)
	require.NoError(t, c.Delete(ctx, role))
	require.NoError(t, c.Delete(ctx, rb))
	require.NoError(t, c.Delete(ctx, getServiceMonitor(t, c, testRBACNamespace)))

	res, err := reconcileMonitoring(t, c, testRBACNamespace, true)
	require.NoError(t, err)
	assert.Equal(t, ownerRetryInterval, res.RequeueAfter)
	assertNotFound(t, c, rbacKey(), &rbacv1.Role{})
	assertNotFound(t, c, rbacKey(), &rbacv1.RoleBinding{})
	assertNotFound(t, c, serviceMonitorKey(testRBACNamespace), &promv1.ServiceMonitor{})

	// The Deployment is gone and the namespace stays: still nothing is recreated.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(deploy), deploy))
	deploy.Finalizers = nil
	require.NoError(t, c.Update(ctx, deploy))
	assertNotFound(t, c, types.NamespacedName{Namespace: testRBACNamespace, Name: OperatorDeploymentName},
		&appsv1.Deployment{})
	_, err = reconcileMonitoring(t, c, testRBACNamespace, true)
	require.NoError(t, err)
	assertNotFound(t, c, rbacKey(), &rbacv1.Role{})
	assertNotFound(t, c, rbacKey(), &rbacv1.RoleBinding{})
	assertNotFound(t, c, serviceMonitorKey(testRBACNamespace), &promv1.ServiceMonitor{})
}

func TestPlatformMonitoringReconcilerDisabledRemovesManagedObjects(t *testing.T) {
	ctx := context.Background()
	c := newRBACTestClient(t, nil, installedObjects(testRBACNamespace)...)
	_, err := reconcileMonitoring(t, c, testRBACNamespace, true)
	require.NoError(t, err)
	getRBAC(t, c)
	getServiceMonitor(t, c, testRBACNamespace)

	// Restart with the integration disabled (metrics off or not OpenShift).
	res, err := reconcileMonitoring(t, c, testRBACNamespace, false)
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	assertNotFound(t, c, rbacKey(), &rbacv1.Role{})
	assertNotFound(t, c, rbacKey(), &rbacv1.RoleBinding{})
	assertNotFound(t, c, serviceMonitorKey(testRBACNamespace), &promv1.ServiceMonitor{})

	// Disabled never creates anything.
	_, err = reconcileMonitoring(t, c, testRBACNamespace, false)
	require.NoError(t, err)
	assertNotFound(t, c, rbacKey(), &rbacv1.Role{})

	// Objects with the same names that this controller does not manage are left alone.
	foreign := NewPrometheusDiscoveryRole(testRBACNamespace)
	foreign.Labels = map[string]string{"owner": "someone-else"}
	require.NoError(t, c.Create(ctx, foreign))
	_, err = reconcileMonitoring(t, c, testRBACNamespace, false)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, rbacKey(), &rbacv1.Role{}))
}

func TestPlatformMonitoringReconcilerDisabledWithoutServiceMonitorAPI(t *testing.T) {
	role := NewPrometheusDiscoveryRole(testRBACNamespace)
	rb := NewPrometheusDiscoveryRoleBinding(testRBACNamespace)
	c := newRBACTestClient(t, &interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption,
		) error {
			if _, ok := obj.(*promv1.ServiceMonitor); ok {
				return &meta.NoKindMatchError{
					GroupKind: schema.GroupKind{Group: promv1.SchemeGroupVersion.Group, Kind: "ServiceMonitor"},
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}, operatorNamespaceObj(testRBACNamespace), role, rb)

	_, err := reconcileMonitoring(t, c, testRBACNamespace, false)
	require.NoError(t, err, "a non-OpenShift cluster without the ServiceMonitor API must not fail cleanup")
	assertNotFound(t, c, rbacKey(), &rbacv1.Role{})
	assertNotFound(t, c, rbacKey(), &rbacv1.RoleBinding{})
}

func TestPlatformMonitoringReconcilerIsIdempotent(t *testing.T) {
	writes := 0
	funcs := &interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			writes++
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			writes++
			return c.Update(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			writes++
			return c.Delete(ctx, obj, opts...)
		},
	}
	c := newRBACTestClient(t, funcs, installedObjects(testRBACNamespace)...)

	_, err := reconcileMonitoring(t, c, testRBACNamespace, true)
	require.NoError(t, err)
	assert.Equal(t, 4, writes, "first reconcile labels the namespace and creates role, rolebinding and servicemonitor")

	_, err = reconcileMonitoring(t, c, testRBACNamespace, true)
	require.NoError(t, err)
	assert.Equal(t, 4, writes, "second reconcile must not write anything")
}

func TestPlatformMonitoringReconcilerRepairsDrift(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name  string
		drift func(t *testing.T, c client.Client)
	}{
		{
			name: "role deleted",
			drift: func(t *testing.T, c client.Client) {
				require.NoError(t, c.Delete(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{
					Name: PrometheusDiscoveryRBACName, Namespace: testRBACNamespace,
				}}))
			},
		},
		{
			name: "rolebinding deleted",
			drift: func(t *testing.T, c client.Client) {
				require.NoError(t, c.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
					Name: PrometheusDiscoveryRBACName, Namespace: testRBACNamespace,
				}}))
			},
		},
		{
			name: "role rules edited and labels stripped",
			drift: func(t *testing.T, c client.Client) {
				role, _ := getRBAC(t, c)
				role.Rules = []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}}
				role.Labels = nil
				role.OwnerReferences = nil
				require.NoError(t, c.Update(ctx, role))
			},
		},
		{
			name: "rolebinding subject edited",
			drift: func(t *testing.T, c client.Client) {
				_, rb := getRBAC(t, c)
				rb.Subjects = []rbacv1.Subject{{Kind: "ServiceAccount", Name: "someone-else", Namespace: "default"}}
				require.NoError(t, c.Update(ctx, rb))
			},
		},
		{
			name: "rolebinding roleRef points elsewhere",
			drift: func(t *testing.T, c client.Client) {
				_, rb := getRBAC(t, c)
				require.NoError(t, c.Delete(ctx, rb))
				rb = NewPrometheusDiscoveryRoleBinding(testRBACNamespace)
				rb.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"}
				require.NoError(t, c.Create(ctx, rb))
			},
		},
		{
			name: "servicemonitor deleted",
			drift: func(t *testing.T, c client.Client) {
				require.NoError(t, c.Delete(ctx, getServiceMonitor(t, c, testRBACNamespace)))
			},
		},
		{
			name: "servicemonitor skips server verification and drops the scrape class",
			drift: func(t *testing.T, c client.Client) {
				sm := getServiceMonitor(t, c, testRBACNamespace)
				sm.Spec.ScrapeClassName = nil
				sm.Spec.Endpoints[0].TLSConfig = &promv1.TLSConfig{SafeTLSConfig: promv1.SafeTLSConfig{
					InsecureSkipVerify: ptr.To(true),
				}}
				require.NoError(t, c.Update(ctx, sm))
			},
		},
		{
			name: "namespace label removed",
			drift: func(t *testing.T, c client.Client) {
				ns := &corev1.Namespace{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: testRBACNamespace}, ns))
				delete(ns.Labels, operatorconstants.ClusterMonitoringLabelKey)
				require.NoError(t, c.Update(ctx, ns))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newRBACTestClient(t, nil, installedObjects(testRBACNamespace)...)
			_, err := reconcileMonitoring(t, c, testRBACNamespace, true)
			require.NoError(t, err)

			tt.drift(t, c)

			_, err = reconcileMonitoring(t, c, testRBACNamespace, true)
			require.NoError(t, err)

			role, rb := getRBAC(t, c)
			want := NewPrometheusDiscoveryRole(testRBACNamespace)
			assert.Equal(t, want.Rules, role.Rules)
			assert.Equal(t, constants.GHOperatorOwnerLabelVal, role.Labels[constants.GlobalHubOwnerLabelKey])
			assertOwnedByOperatorDeployment(t, role)

			wantRB := NewPrometheusDiscoveryRoleBinding(testRBACNamespace)
			assert.Equal(t, wantRB.Subjects, rb.Subjects)
			assert.Equal(t, wantRB.RoleRef, rb.RoleRef)
			assertOwnedByOperatorDeployment(t, rb)

			sm := getServiceMonitor(t, c, testRBACNamespace)
			assert.Equal(t, NewOperatorServiceMonitor(testRBACNamespace).Spec, sm.Spec)
			assertOwnedByOperatorDeployment(t, sm)

			ns := &corev1.Namespace{}
			require.NoError(t, c.Get(ctx, types.NamespacedName{Name: testRBACNamespace}, ns))
			assert.Equal(t, operatorconstants.ClusterMonitoringLabelVal,
				ns.Labels[operatorconstants.ClusterMonitoringLabelKey])
		})
	}
}

func TestPlatformMonitoringReconcilerKeepsForeignLabelsAndOwners(t *testing.T) {
	role := NewPrometheusDiscoveryRole(testRBACNamespace)
	role.Labels["extra"] = "kept"
	role.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: types.UID("other-uid"),
	}}
	c := newRBACTestClient(t, nil, append(installedObjects(testRBACNamespace), role)...)

	_, err := reconcileMonitoring(t, c, testRBACNamespace, true)
	require.NoError(t, err)

	got, _ := getRBAC(t, c)
	assert.Equal(t, "kept", got.Labels["extra"])
	assert.Len(t, got.OwnerReferences, 2)
}

func TestPlatformMonitoringReconcilerReturnsErrors(t *testing.T) {
	c := newRBACTestClient(t, &interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			return apierrors.NewForbidden(rbacv1.Resource("roles"), obj.GetName(), assert.AnError)
		},
	}, installedObjects(testRBACNamespace)...)

	_, err := reconcileMonitoring(t, c, testRBACNamespace, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to ensure role")
}

func TestPlatformMonitoringReconcilerFiltersObjects(t *testing.T) {
	r := NewPlatformMonitoringReconciler(nil, nil, testRBACNamespace, true)
	assert.True(t, r.isManagedObject(NewPrometheusDiscoveryRole(testRBACNamespace)))
	assert.True(t, r.isManagedObject(NewPrometheusDiscoveryRoleBinding(testRBACNamespace)))
	assert.True(t, r.isManagedObject(NewOperatorServiceMonitor(testRBACNamespace)))
	assert.False(t, r.isManagedObject(NewPrometheusDiscoveryRole("other")))
	assert.False(t, r.isManagedObject(NewOperatorServiceMonitor("other")))
	assert.False(t, r.isManagedObject(&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{
		Name: "other", Namespace: testRBACNamespace,
	}}))
	assert.False(t, r.isManagedObject(&promv1.ServiceMonitor{ObjectMeta: metav1.ObjectMeta{
		Name: PrometheusDiscoveryRBACName, Namespace: testRBACNamespace,
	}}))
	assert.True(t, r.isOperatorNamespace(operatorNamespaceObj(testRBACNamespace)))
	assert.False(t, r.isOperatorNamespace(operatorNamespaceObj("other")))
}

func TestEnsureClusterMonitoringNamespaceLabel(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	t.Run("adds missing label", func(t *testing.T) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "multicluster-global-hub"}}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).Build()

		require.NoError(t, EnsureClusterMonitoringNamespaceLabel(context.Background(), c, "multicluster-global-hub"))

		got := &corev1.Namespace{}
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "multicluster-global-hub"}, got))
		assert.Equal(t, "true", got.Labels[operatorconstants.ClusterMonitoringLabelKey])
	})

	t.Run("repairs wrong label value while preserving existing labels", func(t *testing.T) {
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: "multicluster-global-hub",
				Labels: map[string]string{
					"other": "keep",
					operatorconstants.ClusterMonitoringLabelKey: "false",
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).Build()

		require.NoError(t, EnsureClusterMonitoringNamespaceLabel(context.Background(), c, "multicluster-global-hub"))

		got := &corev1.Namespace{}
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "multicluster-global-hub"}, got))
		assert.Equal(t, "true", got.Labels[operatorconstants.ClusterMonitoringLabelKey])
		assert.Equal(t, "keep", got.Labels["other"])
	})

	t.Run("no-op when label already set", func(t *testing.T) {
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: "multicluster-global-hub",
				Labels: map[string]string{
					operatorconstants.ClusterMonitoringLabelKey: "true",
				},
			},
		}
		updateCalls := 0
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updateCalls++
				return c.Update(ctx, obj, opts...)
			},
		}).Build()

		require.NoError(t, EnsureClusterMonitoringNamespaceLabel(context.Background(), c, "multicluster-global-hub"))
		assert.Equal(t, 0, updateCalls, "already-labeled namespace should not trigger an unnecessary update")
	})

	t.Run("returns error when namespace is missing", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		err := EnsureClusterMonitoringNamespaceLabel(context.Background(), c, "missing-ns")
		require.Error(t, err)
	})
}

// TestPlatformMonitoringReconcilerStoresScrapeClass applies the operator ServiceMonitor to a
// real API server with the ServiceMonitor CRD used by the KinD e2e clusters and the
// integration tests, and checks that spec.scrapeClass (which makes platform Prometheus present
// its client certificate) is stored rather than pruned, and that a repeated reconcile is a no-op.
func TestPlatformMonitoringReconcilerStoresScrapeClass(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; run via make unit-tests-operator")
	}
	testEnv := &envtest.Environment{
		CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "test", "manifest", "crd",
			"0000_04_monitoring.coreos.com_servicemonitors.crd.yaml")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := testEnv.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = testEnv.Stop() })

	ctx := context.Background()
	c, err := client.New(cfg, client.Options{Scheme: newMonitoringTestScheme(t)})
	require.NoError(t, err)
	const namespace = "global-hub-custom"
	require.NoError(t, c.Create(ctx, operatorNamespaceObj(namespace)))
	deploy := operatorDeploymentIn(namespace)
	deploy.UID = ""
	deploy.Spec = appsv1.DeploymentSpec{
		Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"name": "operator"}},
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"name": "operator"}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "operator", Image: "operator"}}},
		},
	}
	require.NoError(t, c.Create(ctx, deploy))

	r := NewPlatformMonitoringReconciler(c, c, namespace, true)
	_, err = r.Reconcile(ctx, r.request())
	require.NoError(t, err)

	stored := &unstructured.Unstructured{}
	stored.SetGroupVersionKind(promv1.SchemeGroupVersion.WithKind("ServiceMonitor"))
	require.NoError(t, c.Get(ctx, serviceMonitorKey(namespace), stored))
	scrapeClass, found, err := unstructured.NestedString(stored.Object, "spec", "scrapeClass")
	require.NoError(t, err)
	require.True(t, found, "spec.scrapeClass must be stored by the ServiceMonitor CRD, not pruned")
	assert.Equal(t, OperatorMetricsScrapeClass, scrapeClass)
	endpoints, _, err := unstructured.NestedSlice(stored.Object, "spec", "endpoints")
	require.NoError(t, err)
	require.Len(t, endpoints, 1)
	endpoint, ok := endpoints[0].(map[string]interface{})
	require.True(t, ok)
	serverName, found, err := unstructured.NestedString(endpoint, "tlsConfig", "serverName")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "multicluster-global-hub-operator-metrics-service.global-hub-custom.svc", serverName)
	require.Len(t, stored.GetOwnerReferences(), 1)
	assert.Equal(t, deploy.UID, stored.GetOwnerReferences()[0].UID)

	resourceVersion := stored.GetResourceVersion()
	_, err = r.Reconcile(ctx, r.request())
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, serviceMonitorKey(namespace), stored))
	assert.Equal(t, resourceVersion, stored.GetResourceVersion(), "a repeated reconcile must not rewrite the object")
}
