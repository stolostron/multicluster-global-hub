package config

import (
	"fmt"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	globalhubv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha1"
	globalhubv1alpha4 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	"github.com/stolostron/multicluster-global-hub/pkg/constants"
	"github.com/stolostron/multicluster-global-hub/pkg/utils"
)

var labelSelector = labels.SelectorFromSet(
	labels.Set{
		constants.GlobalHubOwnerLabelKey: constants.GHOperatorOwnerLabelVal,
	},
)

func InitCache(config *rest.Config, cacheOpts cache.Options) (cache.Cache, error) {
	cacheOpts.ByObject = byObjectConfig()
	newCache, err := cache.New(config, cacheOpts)
	if err != nil {
		// the three guarded kinds are resolved through the RESTMapper when the cache is
		// created, so a missing CRD fails here - name the likely cause, keep the detail
		return nil, fmt.Errorf("failed to create the operator cache (the MulticlusterGlobalHub, "+
			"MulticlusterGlobalHubAgent and ManagedClusterMigration CRDs must be installed): %w", err)
	}
	return newCache, nil
}

// byObjectConfig returns the per-object cache configuration of the operator.
// The MulticlusterGlobalHub, MulticlusterGlobalHubAgent and ManagedClusterMigration caches
// are restricted to the operator namespace, so the operator ignores misplaced copies of
// these resources that a namespace-scoped user can create via OLMv0 role aggregation
// (CVE-2026-133354). Scoping these three kinds requires their CRDs to be installed when
// the cache is created (the RESTMapper must resolve each GVK). That is safe under OLM,
// because all three CRDs ship in the same CSV as the operator.
func byObjectConfig() map[client.Object]cache.ByObject {
	return map[client.Object]cache.ByObject{
		// addon installer: transport credentials and image pull secret
		// global hub controller
		&corev1.Secret{}: {
			Namespaces: map[string]cache.Config{
				utils.GetDefaultNamespace(): {},
			},
		},
		// global hub condition controller(status changed)
		// global hub controller(spec changed)
		&appsv1.Deployment{}: {
			Namespaces: map[string]cache.Config{
				utils.GetDefaultNamespace(): {LabelSelector: labelSelector},
			},
		},
		// global hub controller - postgres
		&appsv1.StatefulSet{}: {
			Namespaces: map[string]cache.Config{
				utils.GetDefaultNamespace(): {LabelSelector: labelSelector},
			},
		},
		// global hub controller
		&corev1.Service{}: {
			Namespaces: map[string]cache.Config{
				utils.GetDefaultNamespace(): {LabelSelector: labelSelector},
			},
		},
		// global hub controller
		&corev1.ServiceAccount{}: {
			Namespaces: map[string]cache.Config{
				utils.GetDefaultNamespace(): {LabelSelector: labelSelector},
			},
		},
		// global hub controller: postgresCA and custom alert
		&corev1.ConfigMap{}: {
			Namespaces: map[string]cache.Config{
				utils.GetDefaultNamespace(): {},
			},
		},
		// global hub controller
		&rbacv1.Role{}: {
			Namespaces: map[string]cache.Config{
				utils.GetDefaultNamespace(): {LabelSelector: labelSelector},
			},
		},
		&rbacv1.RoleBinding{}: {
			Namespaces: map[string]cache.Config{
				utils.GetDefaultNamespace(): {LabelSelector: labelSelector},
			},
		},
		&rbacv1.ClusterRole{}: {
			Label: labelSelector,
		},
		&rbacv1.ClusterRoleBinding{}: {
			Label: labelSelector,
		},
		&corev1.Namespace{}: {
			Field: fields.SelectorFromSet(
				fields.Set{
					"metadata.name": utils.GetDefaultNamespace(),
				},
			),
		},
		&corev1.PersistentVolumeClaim{}: {
			Namespaces: map[string]cache.Config{
				utils.GetDefaultNamespace(): {},
			},
		},
		&admissionregistrationv1.MutatingWebhookConfiguration{}: {
			Label: labelSelector,
		},
		// global hub operator: only reconcile the singleton resources in the operator namespace
		&globalhubv1alpha4.MulticlusterGlobalHub{}: {
			Namespaces: map[string]cache.Config{
				utils.GetDefaultNamespace(): {},
			},
		},
		&globalhubv1alpha1.MulticlusterGlobalHubAgent{}: {
			Namespaces: map[string]cache.Config{
				utils.GetDefaultNamespace(): {},
			},
		},
		&migrationv1alpha1.ManagedClusterMigration{}: {
			Namespaces: map[string]cache.Config{
				utils.GetDefaultNamespace(): {},
			},
		},
	}
}
