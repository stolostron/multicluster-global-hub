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
	"fmt"
	"time"

	promv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	operatorconstants "github.com/stolostron/multicluster-global-hub/operator/pkg/constants"
	"github.com/stolostron/multicluster-global-hub/pkg/constants"
)

const (
	// PrometheusDiscoveryRBACName names the Role and RoleBinding that let platform
	// Prometheus discover the operator metrics ServiceMonitor target.
	PrometheusDiscoveryRBACName = "multicluster-global-hub-operator-prometheus-k8s"
	// PrometheusServiceAccountName is the OpenShift platform Prometheus service account.
	PrometheusServiceAccountName = "prometheus-k8s"
	// PrometheusServiceAccountNamespace is the namespace of the platform Prometheus service account.
	PrometheusServiceAccountNamespace = "openshift-monitoring"
	// OperatorDeploymentName is the operator Deployment name in both the OLM CSV and config/manager.
	OperatorDeploymentName = "multicluster-global-hub-operator"
	// OperatorServiceMonitorName names the ServiceMonitor for the operator metrics endpoint.
	OperatorServiceMonitorName = "multicluster-global-hub-operator-metrics-monitor"
	// OperatorMetricsServiceName is the metrics Service shipped in the bundle and config/rbac.
	OperatorMetricsServiceName = "multicluster-global-hub-operator-metrics-service"
	// OperatorMetricsScrapeClass is the OpenShift platform monitoring scrape class that makes
	// Prometheus present its client certificate.
	OperatorMetricsScrapeClass = "tls-client-certificate-auth"
	// OperatorMetricsScrapeInterval is the scrape interval of the operator ServiceMonitor.
	OperatorMetricsScrapeInterval = "60s"
	// OpenShiftAPIServerCRDName is the CRD of the OpenShift cluster APIServer config, which the
	// operator also reads for the TLS security profile. Its presence identifies OpenShift.
	OpenShiftAPIServerCRDName = "apiservers.config.openshift.io"

	operatorNameLabelValue       = "multicluster-global-hub-operator"
	platformMonitoringController = "operator-platform-monitoring"
	// ownerRetryInterval is how often creation is retried while the operator Deployment that
	// owns the managed objects is missing or being deleted. The Deployment is not in the
	// (label-filtered) operator cache, so it cannot be watched.
	ownerRetryInterval = 30 * time.Second
)

// ownerScheme resolves the Deployment GVK for owner references.
var ownerScheme = func() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(appsv1.AddToScheme(s))
	return s
}()

// +kubebuilder:rbac:groups="rbac.authorization.k8s.io",resources=roles;rolebindings,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=services;endpoints;pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get

// PlatformMonitoringEnabled reports whether the operator metrics endpoint is integrated with
// OpenShift platform monitoring: metrics are served with client-certificate auth (not
// disabled with bind address "0" and not in the insecure loopback development mode) and the
// cluster is OpenShift. The cluster is only queried when metrics are served.
func PlatformMonitoringEnabled(ctx context.Context, reader client.Reader,
	metricsBindAddress string, insecureLoopback bool,
) (bool, error) {
	if metricsBindAddress == "0" || insecureLoopback {
		return false, nil
	}
	return IsOpenShift(ctx, reader)
}

// IsOpenShift reports whether the cluster serves the OpenShift APIServer config CRD.
func IsOpenShift(ctx context.Context, reader client.Reader) (bool, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	err := reader.Get(ctx, types.NamespacedName{Name: OpenShiftAPIServerCRDName}, crd)
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsNotFound(err):
		return false, nil
	default:
		return false, fmt.Errorf("failed to check for CRD %s: %w", OpenShiftAPIServerCRDName, err)
	}
}

// NewOperatorServiceMonitor returns the desired ServiceMonitor for the operator metrics
// endpoint in namespace. The TLS server name is the metrics Service DNS name in that
// namespace, matching the service-ca serving certificate, so server verification stays on.
func NewOperatorServiceMonitor(namespace string) *promv1.ServiceMonitor {
	return &promv1.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      OperatorServiceMonitorName,
			Namespace: namespace,
			Labels:    managedLabels(map[string]string{"name": operatorNameLabelValue}),
		},
		Spec: promv1.ServiceMonitorSpec{
			ScrapeClassName: ptr.To(OperatorMetricsScrapeClass),
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{"name": operatorNameLabelValue},
			},
			NamespaceSelector: promv1.NamespaceSelector{MatchNames: []string{namespace}},
			Endpoints: []promv1.Endpoint{{
				Port:     "https",
				Path:     "/metrics",
				Scheme:   "https",
				Interval: OperatorMetricsScrapeInterval,
				TLSConfig: &promv1.TLSConfig{SafeTLSConfig: promv1.SafeTLSConfig{
					ServerName: ptr.To(fmt.Sprintf("%s.%s.svc", OperatorMetricsServiceName, namespace)),
				}},
			}},
		},
	}
}

// NewPrometheusDiscoveryRole returns the desired Role granting the read-only service
// discovery verbs platform Prometheus needs for ServiceMonitor targets in namespace.
func NewPrometheusDiscoveryRole(namespace string) *rbacv1.Role {
	discoveryVerbs := []string{"get", "list", "watch"}
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      PrometheusDiscoveryRBACName,
			Namespace: namespace,
			Labels:    managedLabels(nil),
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{"services", "endpoints", "pods"},
				Verbs:     discoveryVerbs,
			},
			{
				APIGroups: []string{"discovery.k8s.io"},
				Resources: []string{"endpointslices"},
				Verbs:     discoveryVerbs,
			},
		},
	}
}

// NewPrometheusDiscoveryRoleBinding returns the desired RoleBinding that binds the
// discovery Role to openshift-monitoring/prometheus-k8s.
func NewPrometheusDiscoveryRoleBinding(namespace string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      PrometheusDiscoveryRBACName,
			Namespace: namespace,
			Labels:    managedLabels(nil),
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "Role",
			Name:     PrometheusDiscoveryRBACName,
		},
		Subjects: []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      PrometheusServiceAccountName,
			Namespace: PrometheusServiceAccountNamespace,
		}},
	}
}

// managedLabels adds the operator managed-by label, which the operator cache requires to
// see namespaced Roles and RoleBindings (config.InitCache) and which marks the objects
// this controller may delete.
func managedLabels(extra map[string]string) map[string]string {
	labels := map[string]string{
		constants.GlobalHubOwnerLabelKey: constants.GHOperatorOwnerLabelVal,
	}
	for k, v := range extra {
		labels[k] = v
	}
	return labels
}

// EnsureClusterMonitoringNamespaceLabel ensures the target namespace carries
// openshift.io/cluster-monitoring="true" so OpenShift platform Prometheus discovers
// the operator ServiceMonitor even when MGH reconciliation is degraded.
func EnsureClusterMonitoringNamespaceLabel(ctx context.Context, c client.Client, namespaceName string) error {
	if c == nil || namespaceName == "" {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		ns := &corev1.Namespace{}
		if err := c.Get(ctx, types.NamespacedName{Name: namespaceName}, ns); err != nil {
			return err
		}
		if ns.Labels[operatorconstants.ClusterMonitoringLabelKey] == operatorconstants.ClusterMonitoringLabelVal {
			return nil
		}
		if ns.Labels == nil {
			ns.Labels = make(map[string]string)
		}
		ns.Labels[operatorconstants.ClusterMonitoringLabelKey] = operatorconstants.ClusterMonitoringLabelVal
		return c.Update(ctx, ns)
	})
}

// PlatformMonitoringReconciler integrates the operator metrics endpoint with OpenShift
// platform monitoring in the operator namespace. When enabled it keeps:
//   - the openshift.io/cluster-monitoring namespace label,
//   - the operator ServiceMonitor, whose TLS server name uses the actual namespace,
//   - the Role and RoleBinding that let openshift-monitoring/prometheus-k8s discover the target.
//
// The ServiceMonitor, Role and RoleBinding are owned by the operator Deployment, so the
// garbage collector removes them on uninstall; they are never created without that owner.
// When disabled it deletes the ServiceMonitor, Role and RoleBinding it manages; the namespace
// label is left in place because the MGH controllers also set it on the MGH namespace.
type PlatformMonitoringReconciler struct {
	reader    client.Reader
	client    client.Client
	namespace string
	enabled   bool
}

// NewPlatformMonitoringReconciler creates the reconciler for namespace. reader should be
// uncached so that objects stripped of the managed-by label are still found.
func NewPlatformMonitoringReconciler(
	reader client.Reader, c client.Client, namespace string, enabled bool,
) *PlatformMonitoringReconciler {
	if reader == nil {
		reader = c
	}
	return &PlatformMonitoringReconciler{reader: reader, client: c, namespace: namespace, enabled: enabled}
}

// Reconcile ensures or removes the managed objects; the request key is ignored.
func (r *PlatformMonitoringReconciler) Reconcile(ctx context.Context, _ reconcile.Request) (
	reconcile.Result, error,
) {
	if !r.enabled {
		return reconcile.Result{}, r.removeManagedObjects(ctx)
	}

	owner, err := r.operatorDeployment(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}
	if owner == nil {
		return reconcile.Result{RequeueAfter: ownerRetryInterval}, nil
	}

	if err := EnsureClusterMonitoringNamespaceLabel(ctx, r.client, r.namespace); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to ensure cluster-monitoring label on namespace %s: %w",
			r.namespace, err)
	}
	if err := r.ensureRole(ctx, NewPrometheusDiscoveryRole(r.namespace), owner); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to ensure role %s/%s: %w",
			r.namespace, PrometheusDiscoveryRBACName, err)
	}
	if err := r.ensureRoleBinding(ctx, NewPrometheusDiscoveryRoleBinding(r.namespace), owner); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to ensure rolebinding %s/%s: %w",
			r.namespace, PrometheusDiscoveryRBACName, err)
	}
	if err := r.ensureServiceMonitor(ctx, NewOperatorServiceMonitor(r.namespace), owner); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to ensure servicemonitor %s/%s: %w",
			r.namespace, OperatorServiceMonitorName, err)
	}
	return reconcile.Result{}, nil
}

// operatorDeployment returns the operator Deployment used as owner, or nil when it does not
// exist (for example `make run`) or is being deleted (uninstall), in which case nothing is
// created so that no ownerless object can outlive the operator.
func (r *PlatformMonitoringReconciler) operatorDeployment(ctx context.Context) (*appsv1.Deployment, error) {
	deploy := &appsv1.Deployment{}
	err := r.reader.Get(ctx, types.NamespacedName{Namespace: r.namespace, Name: OperatorDeploymentName}, deploy)
	if apierrors.IsNotFound(err) {
		log.Infof("operator deployment %s/%s not found; not creating platform monitoring objects without an owner",
			r.namespace, OperatorDeploymentName)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get operator deployment %s/%s: %w", r.namespace, OperatorDeploymentName, err)
	}
	if !deploy.DeletionTimestamp.IsZero() {
		log.Infof("operator deployment %s/%s is being deleted; not reconciling platform monitoring objects",
			r.namespace, OperatorDeploymentName)
		return nil, nil
	}
	return deploy, nil
}

// removeManagedObjects deletes the ServiceMonitor, Role and RoleBinding this controller
// manages. Objects without the managed-by label are left alone.
func (r *PlatformMonitoringReconciler) removeManagedObjects(ctx context.Context) error {
	for _, obj := range []client.Object{
		&promv1.ServiceMonitor{ObjectMeta: metav1.ObjectMeta{Namespace: r.namespace, Name: OperatorServiceMonitorName}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: r.namespace, Name: PrometheusDiscoveryRBACName}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: r.namespace, Name: PrometheusDiscoveryRBACName}},
	} {
		err := r.reader.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			// Absent, or the ServiceMonitor API is not installed at all.
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to get %T %s/%s: %w", obj, obj.GetNamespace(), obj.GetName(), err)
		}
		if obj.GetLabels()[constants.GlobalHubOwnerLabelKey] != constants.GHOperatorOwnerLabelVal {
			continue
		}
		log.Infof("platform monitoring is disabled; deleting %T %s/%s", obj, obj.GetNamespace(), obj.GetName())
		if err := r.client.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete %T %s/%s: %w", obj, obj.GetNamespace(), obj.GetName(), err)
		}
	}
	return nil
}

func setOwner(owner *appsv1.Deployment, obj client.Object) error {
	return controllerutil.SetOwnerReference(owner, obj, ownerScheme)
}

func mergeLabels(obj client.Object, desired map[string]string) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	for k, v := range desired {
		labels[k] = v
	}
	obj.SetLabels(labels)
}

func (r *PlatformMonitoringReconciler) ensureServiceMonitor(ctx context.Context,
	desired *promv1.ServiceMonitor, owner *appsv1.Deployment,
) error {
	existing := &promv1.ServiceMonitor{}
	err := r.reader.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if apierrors.IsNotFound(err) {
		if err := setOwner(owner, desired); err != nil {
			return err
		}
		log.Infof("creating operator servicemonitor %s/%s", desired.Namespace, desired.Name)
		return r.client.Create(ctx, desired)
	}
	if err != nil {
		return err
	}

	updated := existing.DeepCopy()
	updated.Spec = desired.Spec
	mergeLabels(updated, desired.Labels)
	if err := setOwner(owner, updated); err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(existing, updated) {
		return nil
	}
	log.Infof("repairing operator servicemonitor %s/%s", desired.Namespace, desired.Name)
	return r.client.Update(ctx, updated)
}

func (r *PlatformMonitoringReconciler) ensureRole(ctx context.Context,
	desired *rbacv1.Role, owner *appsv1.Deployment,
) error {
	existing := &rbacv1.Role{}
	err := r.reader.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if apierrors.IsNotFound(err) {
		if err := setOwner(owner, desired); err != nil {
			return err
		}
		log.Infof("creating prometheus discovery role %s/%s", desired.Namespace, desired.Name)
		return r.client.Create(ctx, desired)
	}
	if err != nil {
		return err
	}

	updated := existing.DeepCopy()
	updated.Rules = desired.Rules
	mergeLabels(updated, desired.Labels)
	if err := setOwner(owner, updated); err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(existing, updated) {
		return nil
	}
	log.Infof("repairing prometheus discovery role %s/%s", desired.Namespace, desired.Name)
	return r.client.Update(ctx, updated)
}

func (r *PlatformMonitoringReconciler) ensureRoleBinding(ctx context.Context,
	desired *rbacv1.RoleBinding, owner *appsv1.Deployment,
) error {
	existing := &rbacv1.RoleBinding{}
	err := r.reader.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if err == nil && !equality.Semantic.DeepEqual(existing.RoleRef, desired.RoleRef) {
		// roleRef is immutable: replace the binding.
		log.Infof("replacing prometheus discovery rolebinding %s/%s with a changed roleRef",
			desired.Namespace, desired.Name)
		if err := r.client.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		err = apierrors.NewNotFound(rbacv1.Resource("rolebindings"), desired.Name)
	}
	if apierrors.IsNotFound(err) {
		if err := setOwner(owner, desired); err != nil {
			return err
		}
		log.Infof("creating prometheus discovery rolebinding %s/%s", desired.Namespace, desired.Name)
		return r.client.Create(ctx, desired)
	}
	if err != nil {
		return err
	}

	updated := existing.DeepCopy()
	updated.Subjects = desired.Subjects
	mergeLabels(updated, desired.Labels)
	if err := setOwner(owner, updated); err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(existing, updated) {
		return nil
	}
	log.Infof("repairing prometheus discovery rolebinding %s/%s", desired.Namespace, desired.Name)
	return r.client.Update(ctx, updated)
}

func (r *PlatformMonitoringReconciler) isManagedObject(obj client.Object) bool {
	if obj.GetNamespace() != r.namespace {
		return false
	}
	if _, ok := obj.(*promv1.ServiceMonitor); ok {
		return obj.GetName() == OperatorServiceMonitorName
	}
	return obj.GetName() == PrometheusDiscoveryRBACName
}

func (r *PlatformMonitoringReconciler) isOperatorNamespace(obj client.Object) bool {
	return obj.GetName() == r.namespace
}

func (r *PlatformMonitoringReconciler) request() reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{
		Namespace: r.namespace, Name: platformMonitoringController,
	}}
}

// SetupWithManager registers the reconciler. Like other operator controllers it runs only on
// the elected leader. It always reconciles once on start (creating, or when disabled removing,
// the managed objects, with retries on failure); when enabled it also repairs the objects and
// the namespace label whenever they change. The ServiceMonitor watch is only registered when
// enabled, so clusters without the ServiceMonitor API are not affected.
func (r *PlatformMonitoringReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.namespace == "" {
		return fmt.Errorf("namespace is required for the %s controller", platformMonitoringController)
	}
	b := ctrl.NewControllerManagedBy(mgr).
		Named(platformMonitoringController).
		WatchesRawSource(source.Func(func(_ context.Context,
			q workqueue.TypedRateLimitingInterface[reconcile.Request],
		) error {
			q.Add(r.request())
			return nil
		}))
	if r.enabled {
		enqueue := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
			return []reconcile.Request{r.request()}
		})
		managed := builder.WithPredicates(predicate.NewPredicateFuncs(r.isManagedObject))
		b = b.
			Watches(&rbacv1.Role{}, enqueue, managed).
			Watches(&rbacv1.RoleBinding{}, enqueue, managed).
			Watches(&promv1.ServiceMonitor{}, enqueue, managed).
			Watches(&corev1.Namespace{}, enqueue,
				builder.WithPredicates(predicate.NewPredicateFuncs(r.isOperatorNamespace)))
	}
	return b.Complete(r)
}
