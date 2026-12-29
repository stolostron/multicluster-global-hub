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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/stolostron/multicluster-global-hub/operator/pkg/utils"
)

const (
	operatorName       = "multicluster-global-hub-operator"
	metricsServiceName = operatorName + "-metrics-service"
	serviceMonitorName = operatorName + "-metrics-monitor"

	serviceMonitorRetryInterval = 10 * time.Second
)

// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update

// serviceMonitorReconciler makes the OpenShift platform Prometheus scrape the operator's metrics Service.
type serviceMonitorReconciler struct {
	client.Client
}

// AddServiceMonitorController reconciles the operator ServiceMonitor and the monitoring label of the
// operator namespace. It is triggered by the metrics Service, so it doesn't depend on a MulticlusterGlobalHub.
// If the ServiceMonitor kind isn't served, watching it would stop the manager, so the controller is only
// started once the kind is served.
func AddServiceMonitorController(mgr ctrl.Manager, namespace string) error {
	served, err := serviceMonitorServed(mgr.GetRESTMapper())
	if err != nil {
		return err
	}
	if served {
		return setupServiceMonitorController(mgr, namespace)
	}

	log.Warnf("ServiceMonitor is not served, so the operator metrics won't be scraped; checking again every %s",
		serviceMonitorRetryInterval)
	return mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		err := wait.PollUntilContextCancel(ctx, serviceMonitorRetryInterval, false, func(context.Context) (bool, error) {
			served, err := serviceMonitorServed(mgr.GetRESTMapper())
			if err != nil {
				log.Warnf("%v; retrying", err)
			}
			return served, nil
		})
		if err != nil {
			return nil // the manager is stopping
		}
		log.Info("ServiceMonitor is served now, starting the operator servicemonitor controller")
		return setupServiceMonitorController(mgr, namespace)
	}))
}

func serviceMonitorServed(mapper meta.RESTMapper) (bool, error) {
	gvk := promv1.SchemeGroupVersion.WithKind(promv1.ServiceMonitorsKind)
	_, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to check whether %s is served: %w", gvk, err)
	}
	return true, nil
}

func setupServiceMonitorController(mgr ctrl.Manager, namespace string) error {
	service := types.NamespacedName{Namespace: namespace, Name: metricsServiceName}
	enqueueService := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []ctrl.Request {
		return []ctrl.Request{{NamespacedName: service}}
	})
	only := func(key types.NamespacedName) builder.Predicates {
		return builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return client.ObjectKeyFromObject(obj) == key
		}))
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("operatorServiceMonitorController").
		For(&corev1.Service{}, only(service)).
		Watches(&promv1.ServiceMonitor{}, enqueueService,
			only(types.NamespacedName{Namespace: namespace, Name: serviceMonitorName})).
		Watches(&corev1.Namespace{}, enqueueService, only(types.NamespacedName{Name: namespace})).
		Complete(&serviceMonitorReconciler{Client: mgr.GetClient()})
}

func (r *serviceMonitorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	service := &corev1.Service{}
	if err := r.Get(ctx, req.NamespacedName, service); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if service.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}

	if err := utils.EnsureClusterMonitoringLabel(ctx, r.Client, req.Namespace); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to label namespace %s for cluster monitoring: %w", req.Namespace, err)
	}

	sm := &promv1.ServiceMonitor{ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, Name: serviceMonitorName}}
	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, sm, func() error {
		metav1.SetMetaDataLabel(&sm.ObjectMeta, "name", operatorName)
		sm.Spec = serviceMonitorSpec(req.Namespace)
		// Fails if the ServiceMonitor is controlled by something else. Blocking the owner deletion isn't
		// needed, and OpenShift only allows it with the permission to update the finalizers of the owner.
		return controllerutil.SetControllerReference(service, sm, r.Scheme(), controllerutil.WithBlockOwnerDeletion(false))
	})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to reconcile servicemonitor %s: %w", client.ObjectKeyFromObject(sm), err)
	}
	if result != controllerutil.OperationResultNone {
		log.Infof("operator servicemonitor %s %s", client.ObjectKeyFromObject(sm), result)
	}
	return ctrl.Result{}, nil
}

func serviceMonitorSpec(namespace string) promv1.ServiceMonitorSpec {
	return promv1.ServiceMonitorSpec{
		Selector:          metav1.LabelSelector{MatchLabels: map[string]string{"name": operatorName}},
		NamespaceSelector: promv1.NamespaceSelector{MatchNames: []string{namespace}},
		Endpoints: []promv1.Endpoint{{ // #nosec G101 -- the path of a token file, not a credential
			Port:     "https",
			Path:     "/metrics",
			Scheme:   "https",
			Interval: "60s",
			// The token and the CA are mounted in the platform Prometheus pods.
			//nolint:staticcheck // the replacement, authorization, can't reference a file
			BearerTokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token",
			TLSConfig: &promv1.TLSConfig{
				CAFile: "/etc/prometheus/configmaps/serving-certs-ca-bundle/service-ca.crt",
				SafeTLSConfig: promv1.SafeTLSConfig{
					ServerName: new(fmt.Sprintf("%s.%s.svc", metricsServiceName, namespace)),
				},
			},
		}},
	}
}
