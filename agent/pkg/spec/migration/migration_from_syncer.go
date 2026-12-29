// Copyright (c) 2025 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	cecontext "github.com/cloudevents/sdk-go/v2/context"
	cetypes "github.com/cloudevents/sdk-go/v2/types"
	apiconstants "github.com/stolostron/cluster-lifecycle-api/constants"
	klusterletv1alpha1 "github.com/stolostron/cluster-lifecycle-api/klusterletconfig/v1alpha1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer/yaml"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	clusterv1beta1 "open-cluster-management.io/api/cluster/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/stolostron/multicluster-global-hub/agent/pkg/configs"
	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	"github.com/stolostron/multicluster-global-hub/pkg/bundle/migration"
	eventversion "github.com/stolostron/multicluster-global-hub/pkg/bundle/version"
	"github.com/stolostron/multicluster-global-hub/pkg/constants"
	"github.com/stolostron/multicluster-global-hub/pkg/enum"
	"github.com/stolostron/multicluster-global-hub/pkg/transport"
	genericproducer "github.com/stolostron/multicluster-global-hub/pkg/transport/producer"
	"github.com/stolostron/multicluster-global-hub/pkg/utils"
)

const (
	// Error message templates
	errFailedToSendEvent = "failed to send event(%s) from %s to %s: %v"

	// Resource naming
	klusterletConfigNamePrefix = "migration-"
	bootstrapSecretNamePrefix  = "bootstrap-"

	// Annotations
	KlusterletConfigAnnotation = "agent.open-cluster-management.io/klusterlet-config"
	kubectlConfigAnnotation    = "kubectl.kubernetes.io/last-applied-configuration"

	// VeleroRestoreNameLabel is used to mark ImageClusterInstall resources as restored by velero.
	// This label is required to prevent the image-based-install-operator from reconciling the resource.
	// Reference: https://github.com/openshift/image-based-install-operator/blob/main/controllers/
	// imageclusterinstall_controller.go#L118
	VeleroRestoreNameLabel = "velero.io/restore-name"

	// VeleroRestoreStatusAnnotation marks ImageClusterInstall as restored by velero during migration.
	VeleroRestoreStatusAnnotation = "velero.io/restore-status"

	GlobalHubRestoreName = "globalhub"
)

type MigrationSourceSyncer struct {
	client                client.Client
	restConfig            *rest.Config // for init no-cached client of the runtime manager
	transportClient       transport.TransportClient
	transportConfig       *transport.TransportInternalConfig
	bundleVersion         *eventversion.Version
	processingMigrationId string
	clusterErrors         map[string]string
	leafHubName           string
	mu                    sync.Mutex
	completedStages       map[string]string // tracks stage state: "in-progress" or "completed"
}

func NewMigrationSourceSyncer(client client.Client, restConfig *rest.Config,
	transportClient transport.TransportClient,
	agentConfig *configs.AgentConfig,
) *MigrationSourceSyncer {
	return &MigrationSourceSyncer{
		client:          client,
		restConfig:      restConfig,
		transportClient: transportClient,
		transportConfig: agentConfig.TransportConfig,
		bundleVersion:   eventversion.NewVersion(),
		leafHubName:     agentConfig.LeafHubName,
		completedStages: make(map[string]string),
	}
}

func (s *MigrationSourceSyncer) Sync(ctx context.Context, evt *cloudevents.Event) error {
	// Check if this migration event should be skipped
	skip, err := shouldSkipMigrationEvent(ctx, s.client, evt)
	if err != nil {
		return err
	}
	if skip {
		return nil
	}

	ctx = withExpireTime(ctx, parseExpireTime(evt))

	// Parse migration event
	migrationEvent := &migration.MigrationSourceBundle{}
	if err := json.Unmarshal(evt.Data(), migrationEvent); err != nil {
		return fmt.Errorf("failed to unmarshal migration event: %w", err)
	}
	// Populate MigrationId and Stage from CloudEvents extensions
	migrationEvent.MigrationId, migrationEvent.Stage = extractMigrationExtensions(evt)
	log.Debugf("received migration event: migrationId=%s, stage=%s", migrationEvent.MigrationId, migrationEvent.Stage)
	defer func() {
		s.reportStatus(ctx, migrationEvent, err)

		// update the latest migration time into configmap to avoid duplicate processing
		if err := configs.SetSyncTimeState(ctx, s.client, migrationStateKey(evt), evt.Time()); err != nil {
			log.Errorf("failed to update latest migration time: %w", err)
		}
	}()

	err = s.handleStage(ctx, migrationEvent)
	if err != nil {
		return fmt.Errorf("failed to handle migration stage: %w", err)
	}

	return nil
}

// handleStage processes different migration stages
func (s *MigrationSourceSyncer) handleStage(ctx context.Context, event *migration.MigrationSourceBundle) error {
	if event.MigrationId == "" {
		return fmt.Errorf("migrationId is required but not provided in stage %s", event.Stage)
	}

	s.mu.Lock()
	s.clusterErrors = make(map[string]string)

	// Reset state only on a genuine migration switch (new migrationId or first event after restart)
	isNewMigration := s.processingMigrationId == "" ||
		(event.Stage == migrationv1alpha1.PhaseValidating &&
			s.processingMigrationId != event.MigrationId)
	if isNewMigration {
		s.processingMigrationId = event.MigrationId
		s.bundleVersion.Reset()
		s.completedStages = make(map[string]string)
	}

	// Check if migration ID matches for all other stages
	if s.processingMigrationId != event.MigrationId {
		s.mu.Unlock()
		return fmt.Errorf("expected migrationId %s, but got  %s", s.processingMigrationId,
			event.MigrationId)
	}

	// Skip stages that are already completed or in-progress (Rollbacking is excluded since it can repeat)
	if event.Stage != migrationv1alpha1.PhaseRollbacking && s.completedStages[event.Stage] != "" {
		stageState := s.completedStages[event.Stage]
		s.mu.Unlock()
		log.Infof("stage %s already %s for migration %s, skipping",
			event.Stage, stageState, event.MigrationId)
		return nil
	}
	if event.Stage != migrationv1alpha1.PhaseRollbacking {
		s.completedStages[event.Stage] = "in-progress"
	}
	s.mu.Unlock()

	switch event.Stage {
	case migrationv1alpha1.PhaseValidating:
		return s.executeStage(ctx, event, s.validating)
	case migrationv1alpha1.PhaseInitializing:
		return s.executeStage(ctx, event, s.initializing)
	case migrationv1alpha1.PhaseDeploying:
		return s.executeStage(ctx, event, s.deploying)
	case migrationv1alpha1.PhaseRegistering:
		return s.executeStage(ctx, event, s.registering)
	case migrationv1alpha1.PhaseCleaning:
		return s.executeStage(ctx, event, s.cleaning)
	case migrationv1alpha1.PhaseRollbacking:
		return s.executeStage(ctx, event, s.rollbacking)
	default:
		log.Warnf("unknown migration stage: %s", event.Stage)
		return nil
	}
}

// executeStage executes a migration stage with consistent logging
func (s *MigrationSourceSyncer) executeStage(ctx context.Context, source *migration.MigrationSourceBundle,
	stageFunc func(context.Context, *migration.MigrationSourceBundle) error,
) error {
	log.Infof("migration %s started: migrationId=%s, clusters=%v", source.Stage, source.MigrationId,
		source.ManagedClusters)

	if err := stageFunc(ctx, source); err != nil {
		log.Errorf("migration %s failed: migrationId=%s, error=%v",
			source.Stage, source.MigrationId, err)
		// Clear in-progress state on failure so retries can run
		s.mu.Lock()
		if s.processingMigrationId == source.MigrationId {
			delete(s.completedStages, source.Stage)
		}
		s.mu.Unlock()
		return err
	}

	if source.Stage != migrationv1alpha1.PhaseRollbacking {
		s.mu.Lock()
		if s.processingMigrationId == source.MigrationId {
			s.completedStages[source.Stage] = "completed"
		}
		s.mu.Unlock()
	}
	log.Infof("migration %s completed: migrationId=%s", source.Stage, source.MigrationId)
	return nil
}

func (s *MigrationSourceSyncer) cleaning(ctx context.Context, source *migration.MigrationSourceBundle) error {
	// Delete bootstrap secret
	if err := deleteResourceIfExists(ctx, s.client, source.BootstrapSecret, false); err != nil {
		return fmt.Errorf("failed to delete bootstrap secret: %w", err)
	}

	// Delete klusterlet config
	klusterletConfig := &klusterletv1alpha1.KlusterletConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: klusterletConfigNamePrefix + source.ToHub,
		},
	}
	if err := deleteResourceIfExists(ctx, s.client, klusterletConfig, false); err != nil {
		return fmt.Errorf("failed to delete klusterletconfig: %w", err)
	}

	/// Forcefully delete ObservabilityAddon and remove /deprovision finalizers from ZTP resources
	// before cleaning up managed clusters
	log.Infof("cleaning ObservabilityAddon and ZTP resources for %d managed clusters", len(source.ManagedClusters))
	for _, clusterName := range source.ManagedClusters {
		// Migration sets hubAccept to false in source cluster, so cluster deletion will not delete addons
		// We need to forcefully delete ObservabilityAddon resources
		if err := s.deleteObservabilityAddon(ctx, clusterName); err != nil {
			log.Warnf("failed to delete ObservabilityAddon for cluster %s: %v", clusterName, err)
		}
		if err := RemoveDeprovisionFinalizers(ctx, s.client, clusterName); err != nil {
			log.Warnf("failed to remove /deprovision finalizers for cluster %s: %v", clusterName, err)
		}
	}

	// Remove finalizers from BMC credentials secrets for all clusters
	// These secrets contain BMC (Baseboard Management Controller) credentials used by Metal3
	// BareMetalHost resources and must have their finalizers removed to allow proper cleanup
	log.Infof("removing finalizers from BMC credentials secrets for %d managed clusters", len(source.ManagedClusters))
	for _, clusterName := range source.ManagedClusters {
		if err := s.removeBMCSecretFinalizers(ctx, clusterName); err != nil {
			log.Warnf("failed to remove BMC secret finalizers for cluster %s: %v", clusterName, err)
		}
	}

	// Cutover is confirmed: drop this migration's source markers so a cluster that
	// stays on the source hub does not block a later migration.
	for _, clusterName := range source.ManagedClusters {
		if err := s.clearMigrationSourceMarkers(ctx, clusterName, source.MigrationId); err != nil {
			log.Warnf("failed to clear migration markers for cluster %s: %v", clusterName, err)
		}
	}

	// Clean up managed clusters
	log.Infof("cleaning up %d managed clusters", len(source.ManagedClusters))
	return s.deleteClusterIfExists(ctx, source.ManagedClusters)
}

// removeBMCSecretFinalizers removes finalizers from BMC credentials secrets for a cluster
// It lists all BareMetalHost resources, finds their BMC secrets, and removes finalizers
func (s *MigrationSourceSyncer) removeBMCSecretFinalizers(ctx context.Context, clusterName string) error {
	// 1. List all BareMetalHost resources in the cluster namespace
	bmhList := &unstructured.UnstructuredList{}
	bmhList.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "metal3.io",
		Version: "v1alpha1",
		Kind:    "BareMetalHost",
	})
	if err := s.client.List(ctx, bmhList, client.InNamespace(clusterName)); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			log.Debugf("no BareMetalHost resources found for cluster %s", clusterName)
			return nil
		}
		return fmt.Errorf("failed to list BareMetalHost: %w", err)
	}

	// 2. For each BareMetalHost, find and remove finalizers from its BMC credentials secret
	for i := range bmhList.Items {
		bmh := &bmhList.Items[i]
		credentialsName, found, err := unstructured.NestedString(bmh.Object, "spec", "bmc", "credentialsName")
		if err != nil {
			log.Warnf("failed to get credentialsName from BareMetalHost %s/%s: %v",
				clusterName, bmh.GetName(), err)
			continue
		}
		if !found || credentialsName == "" {
			log.Debugf("BareMetalHost %s/%s has no BMC credentials secret", clusterName, bmh.GetName())
			continue
		}

		// 3. Remove finalizers from the BMC credentials secret
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      credentialsName,
				Namespace: clusterName,
			},
		}
		if err := removeFinalizers(ctx, s.client, secret); err != nil {
			log.Warnf("failed to remove finalizers from BMC secret %s in namespace %s: %v",
				credentialsName, clusterName, err)
		} else {
			log.Infof("removed finalizers from BMC secret %s in namespace %s", credentialsName, clusterName)
		}
	}

	return nil
}

// deploying: send clusters and addon config into target hub in batches
func (s *MigrationSourceSyncer) deploying(ctx context.Context, source *migration.MigrationSourceBundle) error {
	fromHub := configs.GetLeafHubName()
	toHub := source.ToHub
	totalClusters := len(source.ManagedClusters)

	migrationBundle := migration.NewMigrationResourceBundle(totalClusters)

	// collect clusters and klusterletAddonConfig for migration
	for _, managedCluster := range source.ManagedClusters {
		// Prepare resources for this cluster
		resourcesList, err := collectMigrationResources(
			ctx, s.client, managedCluster, migrateResources, s.cleanObjectMetadata, s.processResourceByType,
		)
		if err != nil {
			return err
		}

		// collect referenced secrets and configmaps from BareMetalHost, ClusterDeployment, and ImageClusterInstall
		referencedResources, err := s.collectReferencedResources(ctx, managedCluster, resourcesList)
		if err != nil {
			return fmt.Errorf("failed to collect referenced resources for cluster %s: %w", managedCluster, err)
		}

		// The referencedResources should be add before resourcesList
		resourcesList = append(referencedResources, resourcesList...)

		clusterResource := migration.MigrationClusterResource{
			ClusterName:  managedCluster,
			ResourceList: resourcesList,
		}

		// Try to add cluster resource to bundle
		added, err := migrationBundle.AddClusterResource(clusterResource)
		if err != nil {
			return fmt.Errorf("failed to add cluster resource to bundle: %w", err)
		}

		if !added {
			// Bundle is full, send current bundle before adding new cluster
			log.Infof("deploying: migration bundle size limit reached, sending batch with %d clusters to %s",
				len(migrationBundle.MigrationClusterResources), toHub)
			if err := s.sendMigrationBundle(ctx, migrationBundle, totalClusters, fromHub, toHub); err != nil {
				return err
			}

			// Clean and re-add the cluster resource
			migrationBundle.Clean()
			added, err = migrationBundle.AddClusterResource(clusterResource)
			if err != nil {
				return fmt.Errorf("failed to re-add cluster resource to bundle: %w", err)
			}
			if !added {
				return fmt.Errorf("failed to add cluster resource to bundle after resend: cluster %s", managedCluster)
			}
		}
	}

	// Send remaining resources in the bundle
	if !migrationBundle.IsEmpty() {
		log.Infof("deploying: sending final batch with %d clusters to %s",
			len(migrationBundle.MigrationClusterResources), toHub)
		if err := s.sendMigrationBundle(ctx, migrationBundle, totalClusters, fromHub, toHub); err != nil {
			return err
		}
	}

	log.Infof("deploying: successfully sent all migration resources for %d clusters in batches to %s",
		totalClusters, toHub)
	return nil
}

// sendMigrationBundle sends a migration bundle as a CloudEvent with batch tracking information
func (s *MigrationSourceSyncer) sendMigrationBundle(
	ctx context.Context,
	bundle *migration.MigrationResourceBundle,
	totalClusters int,
	fromHub, toHub string,
) error {
	if bundle.IsEmpty() {
		return nil
	}

	payloadBytes, err := json.Marshal(bundle)
	if err != nil {
		return fmt.Errorf("failed to marshal MigrationResourceBundle (%v) - %w", bundle, err)
	}

	eventType := string(enum.ManagedClusterMigrationType)
	expireAfter := remainingExpireTime(expireTimeFromContext(ctx))
	e := utils.ToMigrationEvent(eventType, fromHub, toHub,
		s.processingMigrationId, migrationv1alpha1.PhaseDeploying, expireAfter, payloadBytes)

	topicCtx := cecontext.WithTopic(ctx, s.transportConfig.KafkaCredential.GetMigrationTopic())
	const migrationPublishDeliveryTimeout = 30 * time.Second
	err = wait.ExponentialBackoff(wait.Backoff{
		Duration: 5 * time.Second,
		Factor:   1.0,
		Steps:    6,
	}, func() (bool, error) {
		sendErr := s.sendMigrationEventWithDelivery(topicCtx, e, migrationPublishDeliveryTimeout)
		if sendErr == nil {
			return true, nil
		}
		if !isMigrationTopicAuthorizationError(sendErr) {
			return false, sendErr
		}
		log.Warnf("deploying: gh-migration publish not authorized yet from %s to %s: %v", fromHub, toHub, sendErr)
		return false, nil
	})
	if err != nil {
		return fmt.Errorf(errFailedToSendEvent, eventType, fromHub, toHub, err)
	}

	log.Infof("deploying: sent migration bundle from %s to %s: clusters=%d, totalClusters=%d, size=%d bytes",
		fromHub, toHub, len(bundle.MigrationClusterResources), totalClusters, len(payloadBytes))

	return nil
}

func (s *MigrationSourceSyncer) sendMigrationEventWithDelivery(
	ctx context.Context, evt cloudevents.Event, timeout time.Duration,
) error {
	producer := s.transportClient.GetProducer()
	if gp, ok := producer.(*genericproducer.GenericProducer); ok {
		return gp.SendEventWithDeliveryConfirmation(ctx, evt, timeout)
	}
	return producer.SendEvent(ctx, evt)
}

func isMigrationTopicAuthorizationError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Topic authorization failed") ||
		strings.Contains(msg, "Broker: Topic authorization failed")
}

// processResourceByType applies resource-specific processing based on resource type
func (s *MigrationSourceSyncer) processResourceByType(
	resource *unstructured.Unstructured, migrateResource MigrationResource,
) {
	// Apply resource-specific processing based on resource type
	switch migrateResource.gvk.Kind {
	case "ManagedCluster":
		// Remove ManagedClusterClientConfigs from spec
		unstructured.RemoveNestedField(resource.Object, "spec", "managedClusterClientConfigs")

		// Remove migrating and klusterletconfig annotations from managed cluster
		annotations := resource.GetAnnotations()
		if annotations != nil {
			delete(annotations, constants.ManagedClusterMigrating)
			delete(annotations, KlusterletConfigAnnotation)
			delete(annotations, migrationWindowOptIn)
			delete(annotations, migrationWindowRequest)
			delete(annotations, sourceMigrationMode)
		}
		resource.SetAnnotations(annotations)
	case "ClusterDeployment":
		// Remove pause annotation from ClusterDeployment
		annotations := resource.GetAnnotations()
		if annotations != nil {
			delete(annotations, HivePauseAnnotation)
		}
		resource.SetAnnotations(annotations)
	case "BareMetalHost":
		// Remove pause annotation from BareMetalHost
		annotations := resource.GetAnnotations()
		if annotations != nil {
			delete(annotations, Metal3PauseAnnotation)
		}
		resource.SetAnnotations(annotations)

		// Add cluster backup label with correct value
		labels := resource.GetLabels()
		if labels == nil {
			labels = make(map[string]string)
		}
		if labels[constants.BackupKey] != constants.BackupActivationValue {
			labels[constants.BackupKey] = constants.BackupActivationValue
		}
		resource.SetLabels(labels)
	case "DataImage":
		// Remove pause annotation from DataImage
		annotations := resource.GetAnnotations()
		if annotations != nil {
			delete(annotations, Metal3PauseAnnotation)
		}
		resource.SetAnnotations(annotations)
	case "ImageClusterInstall":
		// Add velero restore label with correct value
		labels := resource.GetLabels()
		if labels == nil {
			labels = make(map[string]string)
		}
		if labels[VeleroRestoreNameLabel] != GlobalHubRestoreName {
			labels[VeleroRestoreNameLabel] = GlobalHubRestoreName
		}
		resource.SetLabels(labels)

		// Add velero restore status annotation with correct value
		annotations := resource.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		if annotations[VeleroRestoreStatusAnnotation] != "true" {
			annotations[VeleroRestoreStatusAnnotation] = "true"
		}
		resource.SetAnnotations(annotations)
	}
}

const sourceMigrationMode = "global-hub.open-cluster-management.io/source-migration-mode"

func modeRecord(id string, scoped bool) string {
	if scoped {
		return "scoped:" + id
	}
	return "legacy:" + id
}

// initializing: attach klusterletconfig(with bootstrap kubeconfig secret) to managed clusters
// Note: Add the "global-hub.open-cluster-management.io/migrating" to avoid the race condition of the cluster
// reported by both target and source hub
func (m *MigrationSourceSyncer) initializing(ctx context.Context, source *migration.MigrationSourceBundle) error {
	if source.BootstrapSecret == nil {
		return fmt.Errorf("bootstrap secret is nil when initializing")
	}
	bootstrapSecret := source.BootstrapSecret
	mch, err := utils.ListMCH(ctx, m.client)
	if err != nil {
		return err
	}
	version := ""
	if mch != nil {
		version = mch.Status.CurrentVersion
		// An empty or unparsable version cannot choose between the scoped and legacy
		// paths. Guessing legacy on an ACM 2.17+/5+ hub leaves the work ReadOnly and only
		// surfaces as a Registering timeout, so fail fast and let the stage retry once
		// the MultiClusterHub reports its version.
		if !knownACMVersion(version) {
			return fmt.Errorf("cannot determine the ACM version from MultiClusterHub %s/%s status.currentVersion %q",
				mch.Namespace, mch.Name, version)
		}
	}
	// On ACM 2.17+ and ACM 5+, the import controller preserves existing klusterlet
	// works under disable-auto-import. Preflight every cluster before any mutation.
	mutateSourceWork := sourceWorkMutationSupported(version)
	var pending []pendingWindow
	if mutateSourceWork {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, remainingExpireTime(expireTimeFromContext(ctx)))
		defer cancel()
		if err := validateScopedBootstrapSecret(source); err != nil {
			return err
		}
		if err := m.validateMigrationSourceWorks(ctx, source.ManagedClusters, source); err != nil {
			return err
		}
	}
	// ensure secret
	currentBootstrapSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:      bootstrapSecret.Name,
		Namespace: bootstrapSecret.Namespace,
	}}
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		operation, err := controllerutil.CreateOrUpdate(ctx, m.client, currentBootstrapSecret, func() error {
			currentBootstrapSecret.Data = bootstrapSecret.Data
			return nil
		})
		log.Infof("bootstrap secret %s is %s", bootstrapSecret.GetName(), operation)
		return err
	})
	if err != nil {
		return fmt.Errorf("failed to create/update bootstrap secret: %w", err)
	}

	// ensure klusterletconfig
	klusterletConfig, err := generateKlusterletConfig(m.client, source.ToHub, bootstrapSecret.Name)
	if err != nil {
		return err
	}
	if err := m.client.Get(ctx, client.ObjectKeyFromObject(klusterletConfig), klusterletConfig); err != nil {
		if apierrors.IsNotFound(err) {
			if err := m.client.Create(ctx, klusterletConfig); err != nil {
				return err
			}
		} else {
			return err
		}
	}

	// update managed cluster annotations to point to the new klusterletconfig
	managedClusters := source.ManagedClusters
	for _, managedCluster := range managedClusters {
		if err := m.markClusterMigrating(
			ctx, managedCluster, source, klusterletConfig.GetName(), mutateSourceWork,
		); err != nil {
			return err
		}

		// Add pause annotation to ClusterDeployment
		if err := AddPauseAnnotations(ctx, m.client, managedCluster); err != nil {
			log.Warnf("failed to add pause annotations for cluster %s: %v", managedCluster, err)
		}
		log.Infof("successfully add pause annotations from cluster: %s", managedCluster)

		// Prepare the migration payload while the work is still ReadOnly, then
		// request a scoped update window and require controller acknowledgement.
		if mutateSourceWork {
			w, err := m.stageMigrationWindow(ctx, managedCluster, source, currentBootstrapSecret)
			if err != nil {
				return err
			}
			pending = append(pending, w)
		}
	}
	// All requests are visible to MIC before the first wait. The batch shares one
	// budget that scales with its size, not a fresh minute per cluster.
	if len(pending) > 0 {
		ackCtx, cancel := context.WithTimeout(ctx, windowAckBudget(len(pending)))
		defer cancel()
		for _, w := range pending {
			err := m.waitForMigrationWindowActive(ackCtx, w.cluster, w.request, currentBootstrapSecret.Name, w.klusterlet)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// validateScopedBootstrapSecret checks the target bootstrap Secret the scoped path
// stages into the source work.
func validateScopedBootstrapSecret(source *migration.MigrationSourceBundle) error {
	bootstrapSecret := source.BootstrapSecret
	if bootstrapSecret.Name != bootstrapSecretNamePrefix+source.ToHub ||
		bootstrapSecret.Namespace != "multicluster-engine" ||
		len(bootstrapSecret.Data["kubeconfig"]) == 0 {
		return fmt.Errorf(
			"initializing requires a target bootstrap Secret in multicluster-engine with nonempty kubeconfig",
		)
	}
	// The payload carries the target Secret next to the spoke's own bootstrap Secret
	// and the current-hub copy. A target hub whose name maps onto either identity
	// would overwrite a credential the klusterlet still needs.
	if bootstrapSecret.Name == currentHubBootstrapKubeconfigName ||
		bootstrapSecret.Name == sourceBootstrapKubeconfigName {
		return fmt.Errorf("target hub %q maps to reserved bootstrap Secret name %s; rename the target hub",
			source.ToHub, bootstrapSecret.Name)
	}
	return nil
}

// markClusterMigrating records the migration mode, points the cluster at the
// migration KlusterletConfig and disables auto-import.
func (m *MigrationSourceSyncer) markClusterMigrating(
	ctx context.Context, managedCluster string, source *migration.MigrationSourceBundle,
	klusterletConfigName string, mutateSourceWork bool,
) error {
	mc := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: managedCluster,
		},
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := m.client.Get(ctx, client.ObjectKeyFromObject(mc), mc); err != nil {
			return err
		}
		currentAnnotations := mc.GetAnnotations()
		if currentAnnotations == nil {
			currentAnnotations = make(map[string]string)
		}
		mode := modeRecord(source.MigrationId, mutateSourceWork)
		if existing := currentAnnotations[sourceMigrationMode]; existing != "" && existing != mode {
			// The same migration switching paths, or another migration whose window is
			// still requested, is a real conflict. A mode left by a finished migration
			// (Global Hub runs one migration at a time) is replaced.
			_, hasOptIn := currentAnnotations[migrationWindowOptIn]
			_, hasRequest := currentAnnotations[migrationWindowRequest]
			if existing == modeRecord(source.MigrationId, !mutateSourceWork) || hasOptIn || hasRequest {
				return fmt.Errorf("migration mode conflict on %s", managedCluster)
			}
			log.Infof("replacing stale migration mode %q on managed cluster %s", existing, managedCluster)
		}
		currentAnnotations[sourceMigrationMode] = mode
		currentAnnotations[KlusterletConfigAnnotation] = klusterletConfigName
		currentAnnotations[constants.ManagedClusterMigrating] = ""
		// Disable auto-import to prevent the controller from generating kubeconfigs from both the source and
		// target hubs, which could override the kubeconfigs used for switching hubs.
		// code reference: https://github.com/stolostron/managedcluster-import-controller/blob/main/pkg/controller/
		// autoimport/autoimport_controller.go#L97
		currentAnnotations[apiconstants.DisableAutoImportAnnotation] = ""
		mc.SetAnnotations(currentAnnotations)

		err := m.client.Update(ctx, mc)
		if err != nil {
			return err
		}
		log.Infof("managed clusters %s is updated", mc.GetName())
		return nil
	})
}

// pendingWindow is a requested scoped window still awaiting controller acknowledgement.
type pendingWindow struct{ cluster, request, klusterlet string }

// stageMigrationWindow stages the migration payload once the import controller has
// locked the source work, then requests the scoped update window for it.
func (m *MigrationSourceSyncer) stageMigrationWindow(
	ctx context.Context, managedCluster string, source *migration.MigrationSourceBundle,
	currentBootstrapSecret *corev1.Secret,
) (pendingWindow, error) {
	// Stage the payload only after the import controller has reacted to
	// disable-auto-import and stamped the Klusterlet ReadOnly.
	lockCtx, cancelLock := context.WithTimeout(ctx, windowAckTimeout)
	_, err := m.waitForSourceWorkLocked(lockCtx, managedCluster)
	cancelLock()
	if err != nil {
		return pendingWindow{}, err
	}
	preparedWork, klusterletName, err := m.prepareMigrationSourceWork(
		ctx,
		managedCluster,
		source,
		currentBootstrapSecret,
	)
	if err != nil {
		return pendingWindow{}, fmt.Errorf("failed to prepare source work for cluster %s: %w", managedCluster, err)
	}
	now := time.Now().UTC()
	deadline := now.Add(remainingExpireTime(expireTimeFromContext(ctx)))
	encodedReq, err := newMigrationWindowRequest(
		preparedWork,
		source.MigrationId,
		currentBootstrapSecret.Name,
		deadline,
		now,
	)
	if err != nil {
		return pendingWindow{}, fmt.Errorf("failed to build migration window request for cluster %s: %w", managedCluster, err)
	}
	if err := m.requestMigrationWindow(ctx, managedCluster, source.MigrationId, encodedReq); err != nil {
		return pendingWindow{}, fmt.Errorf("failed to request migration window for cluster %s: %w", managedCluster, err)
	}
	return pendingWindow{managedCluster, encodedReq, klusterletName}, nil
}

// generateKlusterletConfig generate the klusterletconfig for migration
func generateKlusterletConfig(client client.Client, targetHub, bootstrapSecretName string) (
	*unstructured.Unstructured, error,
) {
	mch, err := utils.ListMCH(context.Background(), client)
	if err != nil {
		return nil, err
	}
	if mch == nil {
		return nil, fmt.Errorf("no MCH found")
	}

	klusterletConfig213 := fmt.Sprintf(`
apiVersion: config.open-cluster-management.io/v1alpha1
kind: KlusterletConfig
metadata:
  name: %s
spec:
  bootstrapKubeConfigs:
    type: "LocalSecrets"
    localSecretsConfig:
      kubeConfigSecrets:
      - name: "%s"`, klusterletConfigNamePrefix+targetHub, bootstrapSecretName)

	klusterletConfig214 := fmt.Sprintf(`
apiVersion: config.open-cluster-management.io/v1alpha1
kind: KlusterletConfig
metadata:
  name: %s
spec:
  multipleHubsConfig:
    genBootstrapKubeConfigStrategy: "IncludeCurrentHub"
    bootstrapKubeConfigs:
      type: "LocalSecrets"
      localSecretsConfig:
        kubeConfigSecrets:
        - name: "%s"`, klusterletConfigNamePrefix+targetHub, bootstrapSecretName)

	klusterletConfig := klusterletConfig214
	if isACM213(mch.Status.CurrentVersion) {
		klusterletConfig = klusterletConfig213
	}

	// Decode YAML into Unstructured object using runtime.Decoder
	dec := yaml.NewDecodingSerializer(unstructured.UnstructuredJSONScheme)
	obj := &unstructured.Unstructured{}
	_, _, err = dec.Decode([]byte(klusterletConfig), nil, obj)
	if err != nil {
		return nil, err
	}

	return obj, err
}

func (m *MigrationSourceSyncer) registering(
	ctx context.Context, migratingEvt *migration.MigrationSourceBundle,
) error {
	ctx, cancel := context.WithTimeout(ctx, remainingExpireTime(expireTimeFromContext(ctx)))
	defer cancel()
	c, err := m.migrationSourceClient()
	if err != nil {
		return err
	}
	var scoped bool
	for i, name := range migratingEvt.ManagedClusters {
		mc := &clusterv1.ManagedCluster{}
		if err := c.Get(ctx, client.ObjectKey{Name: name}, mc); err != nil {
			return fmt.Errorf("read initialization mode for %s: %w", name, err)
		}
		mode := mc.Annotations[sourceMigrationMode]
		useWindow := mode == modeRecord(migratingEvt.MigrationId, true)
		if !useWindow && mode != modeRecord(migratingEvt.MigrationId, false) {
			return fmt.Errorf("missing or foreign initialization mode for %s", name)
		}
		if i > 0 && scoped != useWindow {
			return fmt.Errorf("inconsistent initialization modes in migration batch")
		}
		scoped = useWindow
	}
	if scoped {
		// The window opened in Initializing expires with that stage's deadline;
		// extend it to this stage's deadline before the Applied gate relies on it.
		requests, err := m.renewMigrationWindows(ctx, migratingEvt)
		if err != nil {
			return err
		}
		appliedGens, alreadyClosed, err := m.waitForMigrationSourceWorksApplied(ctx, migratingEvt, requests)
		if err != nil {
			return err
		}
		if err := m.recordMigrationSourceWorksApplied(ctx, migratingEvt, appliedGens); err != nil {
			return err
		}
		if err := m.closeMigrationWindows(
			ctx, migratingEvt.ManagedClusters, alreadyClosed, migratingEvt.MigrationId, "",
		); err != nil {
			return err
		}
	}
	return m.disableHubAcceptsClient(ctx, migratingEvt.ManagedClusters)
}

func (m *MigrationSourceSyncer) disableHubAcceptsClient(ctx context.Context, managedClusters []string) error {
	apiClient, err := m.migrationSourceClient()
	if err != nil {
		return err
	}
	// set the hub accept client into false to trigger the re-registering
	for _, managedCluster := range managedClusters {
		log.Debugf("updating managed cluster %s to set HubAcceptsClient as false", managedCluster)
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			mc := &clusterv1.ManagedCluster{}
			if err := apiClient.Get(ctx, types.NamespacedName{
				Name: managedCluster,
			}, mc); err != nil {
				return err
			}
			if !mc.Spec.HubAcceptsClient {
				return nil
			}

			mc.Spec.HubAcceptsClient = false
			return apiClient.Update(ctx, mc)
		})
		if err != nil {
			return fmt.Errorf("failed to set HubAcceptsClient to false for managed cluster %s: %w", managedCluster, err)
		}
	}
	return nil
}

// parseExpireTime parses the expirytime extension from a CloudEvent into time.Time.
func parseExpireTime(evt *cloudevents.Event) time.Time {
	if evt == nil {
		return time.Time{}
	}
	if val, err := cetypes.ToString(evt.Extensions()[constants.CloudEventExtensionKeyExpireTime]); err == nil {
		if t, err := time.Parse(time.RFC3339, val); err == nil {
			return t
		}
	}
	return time.Time{}
}

// Context key for passing parsed expirytime through the call chain,
// avoiding race conditions when multiple events are processed concurrently.
type expireTimeKeyType struct{}

var expireTimeKey = expireTimeKeyType{}

func withExpireTime(ctx context.Context, expireTime time.Time) context.Context {
	return context.WithValue(ctx, expireTimeKey, expireTime)
}

func expireTimeFromContext(ctx context.Context) time.Time {
	if v, ok := ctx.Value(expireTimeKey).(time.Time); ok {
		return v
	}
	return time.Time{}
}

// remainingExpireTime returns the duration until expireTime.
// Returns 10 minutes if expireTime is zero (not set), or 0 if already past.
func remainingExpireTime(expireTime time.Time) time.Duration {
	if expireTime.IsZero() {
		log.Warnf("expirytime not set, falling back to default 10 minutes")
		return 10 * time.Minute
	}
	if remaining := time.Until(expireTime); remaining > 0 {
		return remaining
	}
	return 0
}

func ReportMigrationStatus(
	ctx context.Context,
	transportClient transport.TransportClient,
	migrationBundle *migration.MigrationStatusBundle,
	version *eventversion.Version,
	expireTime time.Time,
) error {
	source := configs.GetLeafHubName()
	clusterName := constants.CloudEventGlobalHubClusterName
	payloadBytes, err := json.Marshal(migrationBundle)
	if err != nil {
		return fmt.Errorf("failed to marshal ManagedClusterMigrationBundle %w", err)
	}

	expireAfter := remainingExpireTime(expireTime)

	version.Incr()
	eventType := string(enum.ManagedClusterMigrationType)
	e := utils.ToMigrationEvent(eventType, source, clusterName,
		migrationBundle.MigrationId, migrationBundle.Stage, expireAfter, payloadBytes)
	e.SetExtension(eventversion.ExtVersion, version.String())
	if transportClient != nil {
		if err := transportClient.GetProducer().SendEvent(ctx, e); err != nil {
			return fmt.Errorf(errFailedToSendEvent, eventType, source, clusterName, err)
		}
		version.Next()
		return nil
	}
	return errors.New("transport client must not be nil")
}

// cleanObjectMetadata removes metadata fields that should not be migrated
func (s *MigrationSourceSyncer) cleanObjectMetadata(obj client.Object) {
	obj.SetManagedFields(nil)
	obj.SetFinalizers(nil)
	obj.SetOwnerReferences(nil)
	obj.SetSelfLink("")
	obj.SetResourceVersion("")
	obj.SetGeneration(0)
	obj.SetUID("")
}

// rollbacking handles rollback operations for different stages
// Based on RollbackStage field, it performs appropriate cleanup actions
func (s *MigrationSourceSyncer) rollbacking(ctx context.Context, spec *migration.MigrationSourceBundle) error {
	log.Infof("performing rollback for stage: %s", spec.RollbackStage)

	switch spec.RollbackStage {
	case migrationv1alpha1.PhaseInitializing:
		return s.rollbackInitializing(ctx, spec)
	case migrationv1alpha1.PhaseDeploying:
		return s.rollbackDeploying(ctx, spec)
	case migrationv1alpha1.PhaseRegistering:
		return s.rollbackRegistering(ctx, spec)
	default:
		return fmt.Errorf("no specific rollback action needed for stage: %s", spec.RollbackStage)
	}
}

// rollbackInitializing removes migration-related annotations from managed clusters
// and cleans up bootstrap secret and KlusterletConfig created during initializing phase
func (s *MigrationSourceSyncer) rollbackInitializing(ctx context.Context,
	migrationSourceHubEvent *migration.MigrationSourceBundle,
) error {
	// 1. Clean up bootstrap secret if it exists
	if migrationSourceHubEvent.BootstrapSecret != nil {
		log.Infof("cleaning up bootstrap secret: %s", migrationSourceHubEvent.BootstrapSecret.Name)
		if err := deleteResourceIfExists(ctx, s.client, migrationSourceHubEvent.BootstrapSecret, false); err != nil {
			return fmt.Errorf("failed to delete bootstrap secret %s: %v", migrationSourceHubEvent.BootstrapSecret.Name, err)
		}
		log.Infof("successfully deleted bootstrap secret: %s", migrationSourceHubEvent.BootstrapSecret.Name)
	}

	// 2. Clean up KlusterletConfig
	klusterletConfig := &klusterletv1alpha1.KlusterletConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: klusterletConfigNamePrefix + migrationSourceHubEvent.ToHub,
		},
	}
	log.Infof("cleaning up KlusterletConfig: %s", klusterletConfig.Name)
	if err := deleteResourceIfExists(ctx, s.client, klusterletConfig, false); err != nil {
		return fmt.Errorf("failed to delete KlusterletConfig %s: %v", klusterletConfig.Name, err)
	}
	log.Infof("successfully deleted KlusterletConfig: %s", klusterletConfig.Name)

	// Restore source works before dropping disable-auto-import so Hive/auto-import
	// cannot reconcile a work that still carries the migration bootstrap kubeconfig.
	var restoreErrs []error
	if s.clusterErrors == nil {
		s.clusterErrors = map[string]string{}
	}
	for _, managedCluster := range migrationSourceHubEvent.ManagedClusters {
		before := &clusterv1.ManagedCluster{}
		if err := s.client.Get(ctx, client.ObjectKey{Name: managedCluster}, before); err != nil &&
			!apierrors.IsNotFound(err) {
			s.clusterErrors[managedCluster] = err.Error()
			continue
		}
		expectedRequest := before.Annotations[migrationWindowRequest]
		if expectedRequest != "" && !ownedByMigration(expectedRequest, migrationSourceHubEvent.MigrationId) {
			s.clusterErrors[managedCluster] = "foreign migration request"
			continue
		}
		if err := s.restoreMigrationSourceWork(ctx, managedCluster, migrationSourceHubEvent); err != nil {
			wrapped := fmt.Errorf("failed to restore source work for cluster %s: %w", managedCluster, err)
			s.clusterErrors[managedCluster] = wrapped.Error()
			restoreErrs = append(restoreErrs, wrapped)
			continue
		}
		log.Infof("cleaning up annotations for managed cluster: %s", managedCluster)

		mc := &clusterv1.ManagedCluster{}
		err := s.client.Get(ctx, types.NamespacedName{Name: managedCluster}, mc)
		if err != nil {
			if apierrors.IsNotFound(err) {
				log.Infof("managed cluster %s not found, skipping annotation cleanup", managedCluster)
				continue
			}
			s.clusterErrors[managedCluster] = fmt.Sprintf("failed to get managed cluster %s: %v", managedCluster, err)
			continue
		}

		annotations := mc.GetAnnotations()
		if annotations == nil {
			log.Infof("no annotations found on managed cluster %s, skipping cleanup", managedCluster)
			continue
		}

		// Check if migration annotations exist
		_, hasMigrating := annotations[constants.ManagedClusterMigrating]
		_, hasKlusterletConfig := annotations[KlusterletConfigAnnotation]
		_, hasDisableAutoImport := annotations[apiconstants.DisableAutoImportAnnotation]
		_, hasAllowUpdate := annotations[migrationWindowOptIn]
		_, hasWindowRequest := annotations[migrationWindowRequest]

		if !hasMigrating && !hasKlusterletConfig && !hasDisableAutoImport && !hasAllowUpdate && !hasWindowRequest &&
			annotations[sourceMigrationMode] == "" {
			log.Infof("no migration annotations found on managed cluster %s, skipping cleanup", managedCluster)
			continue
		}

		// Remove migration-related annotations
		err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			latestCluster := &clusterv1.ManagedCluster{}
			err := s.client.Get(ctx, types.NamespacedName{Name: managedCluster}, latestCluster)
			if err != nil {
				return err
			}
			latestAnnotations := latestCluster.GetAnnotations()
			if req := latestAnnotations[migrationWindowRequest]; req != "" && req != expectedRequest {
				return fmt.Errorf("replacement migration request on %s", managedCluster)
			}
			if mode := latestAnnotations[sourceMigrationMode]; mode != "" &&
				mode != modeRecord(migrationSourceHubEvent.MigrationId, true) &&
				mode != modeRecord(migrationSourceHubEvent.MigrationId, false) {
				return fmt.Errorf("foreign migration mode on %s", managedCluster)
			}
			if latestAnnotations == nil {
				return nil // No annotations to remove
			}
			delete(latestAnnotations, constants.ManagedClusterMigrating)
			delete(latestAnnotations, KlusterletConfigAnnotation)
			delete(latestAnnotations, apiconstants.DisableAutoImportAnnotation)
			delete(latestAnnotations, migrationWindowOptIn)
			delete(latestAnnotations, migrationWindowRequest)
			delete(latestAnnotations, sourceMigrationMode)
			latestCluster.SetAnnotations(latestAnnotations)
			return s.client.Update(ctx, latestCluster)
		})
		if err != nil {
			s.clusterErrors[managedCluster] = fmt.Sprintf("failed to remove annotations from cluster %s: %v",
				managedCluster, err)
			continue
		}

		log.Infof("successfully removed migration annotations from managed cluster: %s", managedCluster)

		// Remove pause annotation from ZTP resources
		if err := RemovePauseAnnotations(ctx, s.client, managedCluster); err != nil {
			s.clusterErrors[managedCluster] = fmt.Sprintf("failed to remove pause annotations for cluster %s: %v",
				managedCluster, err)
			continue
		}
		log.Infof("successfully removed pause annotations for cluster: %s", managedCluster)
	}

	// Prepare detailed result message
	if len(s.clusterErrors) > 0 {
		return errors.Join(
			append(
				restoreErrs,
				fmt.Errorf("failed to rollback %v managed clusters, get more details in events", len(s.clusterErrors)),
			)...,
		)
	}
	return nil
}

// rollbackDeploying handles rollback operations for deploying stage
func (s *MigrationSourceSyncer) rollbackDeploying(ctx context.Context, source *migration.MigrationSourceBundle) error {
	log.Infof("rollback deploying stage for clusters: %v", source.ManagedClusters)

	// For deploying stage rollback, we need to:
	// 1. Clean up migration annotations from managed clusters on source hub
	// 2. The target hub will handle removing the deployed addonConfig and clusters

	// Clean up annotations on source hub - use the enhanced error handling
	if err := s.rollbackInitializing(ctx, source); err != nil {
		// Return error with deploying stage context
		return fmt.Errorf("deploying stage rollback failed: %v", err)
	}

	log.Info("completed deploying stage rollback")
	return nil
}

// rollbackRegistering handles rollback operations for registering stage
func (s *MigrationSourceSyncer) rollbackRegistering(ctx context.Context, spec *migration.MigrationSourceBundle) error {
	log.Infof("rollback registering stage for clusters: %v", spec.ManagedClusters)

	// For registering stage rollback, we may need to:
	// 1. Restore original cluster registration configuration
	// 2. Remove bootstrap secrets
	// 3. Clean up migration annotations
	// 4. Set HubAcceptsClient to true
	if err := s.rollbackDeploying(ctx, spec); err != nil {
		return fmt.Errorf("deploying stage rollback failed: %v", err)
	}

	for _, managedCluster := range spec.ManagedClusters {
		// Delete managed-cluster-lease if exists, aviod the issue mentioned in https://issues.redhat.com/browse/ACM-23842
		if err := s.client.Delete(ctx, &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "managed-cluster-lease",
				Namespace: managedCluster,
			},
		}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete lease for managed cluster %s: %w", managedCluster, err)
		}
		log.Infof("deleted lease for managed cluster %s", managedCluster)

		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			mc := &clusterv1.ManagedCluster{}
			if err := s.client.Get(ctx, types.NamespacedName{
				Name: managedCluster,
			}, mc); err != nil {
				return err
			}
			if mc.Spec.HubAcceptsClient {
				return nil
			}
			mc.Spec.HubAcceptsClient = true
			return s.client.Update(ctx, mc)
		})
		if err != nil {
			return fmt.Errorf("failed to set HubAcceptsClient to true for managed cluster %s: %w", managedCluster, err)
		}
	}

	timeout := remainingExpireTime(expireTimeFromContext(ctx))

	err := wait.PollUntilContextTimeout(
		ctx, 5*time.Second, timeout, true,
		func(context.Context) (done bool, err error) {
			clusterErrors := map[string]string{}
			defer func() {
				if len(clusterErrors) > 0 {
					s.clusterErrors = clusterErrors
				}
			}()
			for _, managedCluster := range spec.ManagedClusters {
				mc := &clusterv1.ManagedCluster{}
				err := s.client.Get(ctx, types.NamespacedName{Name: managedCluster}, mc)
				if err != nil {
					clusterErrors[managedCluster] = err.Error()
					return false, fmt.Errorf("failed to get managed cluster %s: %w", managedCluster, err)
				}
				// awit all the cluster is available in the sources hub
				if !s.isManagedClusterAvailable(mc) {
					log.Debugf("wait for the managed cluster %s to be available in the source hub", managedCluster)
					clusterErrors[managedCluster] = fmt.Sprintf("mcluster %s is not available in the source hub", managedCluster)
					return false, nil
				}
			}
			return true, nil
		},
	)
	if err != nil {
		return fmt.Errorf("failed to rollback registering stage: %w", err)
	}

	log.Infof("successfully rolled back registering stage for clusters: %v", spec.ManagedClusters)
	return nil
}

// reportStatus reports the migration status back to global hub
func (s *MigrationSourceSyncer) reportStatus(ctx context.Context, spec *migration.MigrationSourceBundle, err error) {
	// Don't report if migration ID doesn't match current one(expect the rollbacking status for the initilzing)
	if s.processingMigrationId != spec.MigrationId &&
		(spec.Stage != migrationv1alpha1.PhaseRollbacking && spec.RollbackStage != migrationv1alpha1.PhaseInitializing) {
		return
	}

	errMessage := ""
	if err != nil {
		errMessage = err.Error()
	}
	// Only report cluster list in validating phase
	allManagedClusterList := []string{}
	if spec.Stage == migrationv1alpha1.PhaseValidating {
		allManagedClusterList = spec.ManagedClusters
	}
	reportErr := ReportMigrationStatus(
		cecontext.WithTopic(ctx, s.transportConfig.KafkaCredential.StatusTopic),
		s.transportClient,
		&migration.MigrationStatusBundle{
			MigrationId:     spec.MigrationId,
			Stage:           spec.Stage,
			ErrMessage:      errMessage,
			ManagedClusters: allManagedClusterList,
			ClusterErrors:   s.clusterErrors,
		},
		s.bundleVersion,
		expireTimeFromContext(ctx),
	)

	if reportErr != nil {
		log.Errorf("failed to report migration status for stage %s: %v", spec.Stage, reportErr)
	}
}

// deleteClusterIfExists handles cleaning up multiple clusters
func (s *MigrationSourceSyncer) deleteClusterIfExists(ctx context.Context, clusterNames []string) error {
	var errors []string

	for _, clusterName := range clusterNames {
		log.Debugf("cleaning up managed cluster %s", clusterName)
		if err := s.cleanupSingleCluster(ctx, clusterName); err != nil {
			errors = append(errors, fmt.Sprintf("cluster %s: %v", clusterName, err))
		}
	}

	if len(errors) > 0 {
		return fmt.Errorf("failed to clean up some clusters: %s", strings.Join(errors, "; "))
	}

	return nil
}

// cleanupSingleCluster handles cleanup logic for a single managed cluster
// During cleaning stage, the cluster has successfully migrated to the target hub,
// so we unconditionally delete it from the source hub regardless of HubAcceptsClient status.
func (s *MigrationSourceSyncer) cleanupSingleCluster(ctx context.Context, clusterName string) error {
	mc := &clusterv1.ManagedCluster{}
	if err := s.client.Get(ctx, types.NamespacedName{Name: clusterName}, mc); err != nil {
		if apierrors.IsNotFound(err) {
			log.Debugf("managed cluster %s not found, skipping cleanup", clusterName)
			return nil
		}
		return fmt.Errorf("failed to get managed cluster: %w", err)
	}

	// For cleaning stage, always delete the cluster - it has successfully migrated to target hub
	if err := s.client.Delete(ctx, mc); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete managed cluster: %w", err)
	}
	log.Infof("deleted managed cluster %s", clusterName)
	return nil
}

func ResyncMigrationEvent(ctx context.Context, transportClient transport.TransportClient,
	transportConfig *transport.TransportInternalConfig,
) error {
	return ReportMigrationStatus(
		cecontext.WithTopic(ctx, transportConfig.KafkaCredential.StatusTopic),
		transportClient,
		&migration.MigrationStatusBundle{
			Resync: true,
		}, eventversion.NewVersion(),
		time.Time{},
	)
}

// deleteObservabilityAddon forcefully deletes ObservabilityAddon resources in the cluster namespace
// It removes all finalizers before deletion to ensure the resource can be deleted
func (s *MigrationSourceSyncer) deleteObservabilityAddon(ctx context.Context, clusterName string) error {
	// List all ObservabilityAddon resources in the cluster namespace
	observabilityAddonList := &unstructured.UnstructuredList{}
	observabilityAddonList.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "observability.open-cluster-management.io",
		Version: "v1beta1",
		Kind:    "ObservabilityAddon",
	})

	if err := s.client.List(ctx, observabilityAddonList, client.InNamespace(clusterName)); err != nil {
		if meta.IsNoMatchError(err) {
			log.Debugf("ObservabilityAddon CRD not registered, skipping deletion for cluster %s", clusterName)
			return nil
		}
		if apierrors.IsNotFound(err) {
			log.Debugf("no ObservabilityAddon found in namespace %s", clusterName)
			return nil
		}
		return fmt.Errorf("failed to list ObservabilityAddon in namespace %s: %w", clusterName, err)
	}

	// Forcefully delete each ObservabilityAddon resource
	// Delete first (sets deletionTimestamp), then remove finalizers to allow deletion to complete
	for i := range observabilityAddonList.Items {
		addon := &observabilityAddonList.Items[i]
		log.Infof("forcefully deleting ObservabilityAddon %s/%s", addon.GetNamespace(), addon.GetName())

		// Step 1: Delete the resource (this sets deletionTimestamp if not already set)
		if err := s.client.Delete(ctx, addon); err != nil {
			if !apierrors.IsNotFound(err) {
				log.Warnf("failed to delete ObservabilityAddon %s/%s: %v", addon.GetNamespace(), addon.GetName(), err)
			}
		}

		// Step 2: Remove all finalizers to allow the deletion to complete
		if err := removeFinalizers(ctx, s.client, addon); err != nil {
			return fmt.Errorf("failed to remove finalizers from ObservabilityAddon %s/%s: %w",
				addon.GetNamespace(), addon.GetName(), err)
		}

		log.Infof("successfully deleted ObservabilityAddon %s/%s", addon.GetNamespace(), addon.GetName())
	}

	return nil
}

// validating handles the validating phase - get clusters from placement decisions and validate them
func (s *MigrationSourceSyncer) validating(ctx context.Context, source *migration.MigrationSourceBundle) error {
	// If placement name is provided, get clusters from placement decisions
	if source.PlacementName != "" {
		clusters, err := s.getClustersFromPlacementDecisions(ctx, source.PlacementName)
		if err != nil {
			return fmt.Errorf("failed to get managed clusters from placement decisions: %w", err)
		}
		if len(clusters) == 0 {
			return fmt.Errorf("no managed clusters found in placement %q", source.PlacementName)
		}
		source.ManagedClusters = clusters
	}

	// Validate the clusters
	if len(source.ManagedClusters) > 0 {
		if err := s.validateManagedClusters(ctx, source.ManagedClusters); err != nil {
			return err
		}
		log.Infof("validated %d managed clusters for migration %s", len(source.ManagedClusters), source.MigrationId)
	} else {
		log.Infof("no managed clusters to validate for migration %s", source.MigrationId)
	}

	return nil
}

// getClustersFromPlacementDecisions retrieves cluster list from placement decisions
func (s *MigrationSourceSyncer) getClustersFromPlacementDecisions(
	ctx context.Context,
	placementName string,
) ([]string, error) {
	// List placement decisions that match the placement name
	placementDecisions := &clusterv1beta1.PlacementDecisionList{}
	err := s.client.List(ctx, placementDecisions,
		client.MatchingLabels{clusterv1beta1.PlacementLabel: placementName})
	if err != nil {
		return nil, fmt.Errorf("failed to list placement decisions for placement %s: %w", placementName, err)
	}

	var clusters []string
	for _, decision := range placementDecisions.Items {
		for _, clusterDecision := range decision.Status.Decisions {
			if clusterDecision.ClusterName != "" {
				clusters = append(clusters, clusterDecision.ClusterName)
			}
		}
	}

	log.Infof("found %d managed clusters from placement %s", len(clusters), placementName)
	return clusters, nil
}

// validateManagedClusters validates managed clusters for migration
func (s *MigrationSourceSyncer) validateManagedClusters(ctx context.Context, clusterNames []string) error {
	for _, clusterName := range clusterNames {
		if err := s.validateSingleCluster(ctx, clusterName); err != nil {
			s.clusterErrors[clusterName] = err.Error()
		}
	}

	if len(s.clusterErrors) > 0 {
		return fmt.Errorf("%v managed clusters validation failed, get more details in events", len(s.clusterErrors))
	}

	return nil
}

// validateSingleCluster validates a single managed cluster for migration
func (s *MigrationSourceSyncer) validateSingleCluster(ctx context.Context, clusterName string) error {
	mc := &clusterv1.ManagedCluster{}
	if err := s.client.Get(ctx, types.NamespacedName{Name: clusterName}, mc); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("managed cluster %v is not found in managed hub %v", clusterName, s.leafHubName)
		}
		return fmt.Errorf("failed to get managed cluster %v from managed hub %v: %w", clusterName, s.leafHubName, err)
	}

	// Check if cluster is hosted
	if s.isHostedCluster(mc) {
		return fmt.Errorf(
			"managed cluster %v is imported as hosted mode in managed hub %v, it cannot be migrated",
			clusterName, s.leafHubName,
		)
	}

	// Check if cluster is local cluster
	if mc.Labels != nil && mc.Labels[constants.LocalClusterName] == "true" {
		return fmt.Errorf(
			"managed cluster %v is local cluster in managed hub %v, it cannot be migrated",
			clusterName, s.leafHubName,
		)
	}

	// Check if cluster is available
	if !s.isManagedClusterAvailable(mc) {
		return fmt.Errorf(
			"managed cluster %v is not available in managed hub %v, it cannot be migrated",
			clusterName, s.leafHubName,
		)
	}

	// Check if cluster is a managed hub
	if s.isManagedHub(mc) {
		return fmt.Errorf(
			"managed cluster %v is a managed hub cluster in managed hub %v, it cannot be migrated",
			clusterName, s.leafHubName,
		)
	}

	return nil
}

// isManagedHub checks if the cluster is a managed hub cluster
func (s *MigrationSourceSyncer) isManagedHub(cluster *clusterv1.ManagedCluster) bool {
	if cluster.Annotations == nil {
		return false
	}
	if cluster.Annotations[constants.AnnotationONMulticlusterHub] == "true" {
		return true
	}

	return false
}

// isHostedCluster checks if a managed cluster is hosted
func (s *MigrationSourceSyncer) isHostedCluster(mc *clusterv1.ManagedCluster) bool {
	return mc.Annotations != nil &&
		mc.Annotations[constants.AnnotationClusterDeployMode] == constants.ClusterDeployModeHosted
}

// isManagedClusterAvailable returns true if the ManagedCluster is available
func (s *MigrationSourceSyncer) isManagedClusterAvailable(mc *clusterv1.ManagedCluster) bool {
	for _, cond := range mc.Status.Conditions {
		if cond.Type == clusterv1.ManagedClusterConditionAvailable && cond.Status == "True" {
			return true
		}
	}
	return false
}

// collectReferencedResources collects secrets and configmaps
// referenced by BareMetalHost, ClusterDeployment, and ImageClusterInstall resources
func (s *MigrationSourceSyncer) collectReferencedResources(
	ctx context.Context,
	clusterName string,
	resourcesList []unstructured.Unstructured,
) ([]unstructured.Unstructured, error) {
	var referencedResources []unstructured.Unstructured
	secretNames := make(map[string]bool)    // Track unique secret names
	configMapNames := make(map[string]bool) // Track unique configmap names

	for _, resource := range resourcesList {
		kind := resource.GetKind()

		switch kind {
		case "BareMetalHost":
			if err := s.collectBareMetalHostSecrets(
				ctx, clusterName, &resource, secretNames, &referencedResources,
			); err != nil {
				log.Warnf("failed to collect secrets for BareMetalHost %s: %v", resource.GetName(), err)
			}
		case "ClusterDeployment":
			if err := s.collectClusterDeploymentSecrets(
				ctx, clusterName, &resource, secretNames, &referencedResources,
			); err != nil {
				log.Warnf("failed to collect secrets for ClusterDeployment %s: %v", resource.GetName(), err)
			}
		case "ImageClusterInstall":
			if err := s.collectImageClusterInstallConfigMaps(
				ctx, clusterName, &resource, configMapNames, &referencedResources,
			); err != nil {
				log.Warnf("failed to collect configmaps for ImageClusterInstall %s: %v", resource.GetName(), err)
			}
		}
	}

	return referencedResources, nil
}

// collectBareMetalHostSecrets collects BMC credentials secret referenced by BareMetalHost
func (s *MigrationSourceSyncer) collectBareMetalHostSecrets(
	ctx context.Context,
	clusterName string,
	resource *unstructured.Unstructured,
	secretNames map[string]bool,
	referencedResources *[]unstructured.Unstructured,
) error {
	credentialsName, found, err := unstructured.NestedString(resource.Object, "spec", "bmc", "credentialsName")
	if err != nil {
		return fmt.Errorf("failed to get credentialsName: %w", err)
	}
	if !found || credentialsName == "" {
		return nil
	}

	if secretNames[credentialsName] {
		return nil
	}

	secret, err := s.getSecret(ctx, clusterName, credentialsName)
	if err != nil {
		return fmt.Errorf("failed to get BMC credentials secret %s: %w", credentialsName, err)
	}
	if secret != nil {
		*referencedResources = append(*referencedResources, *secret)
		secretNames[credentialsName] = true
		log.Infof("collected BMC credentials secret %s for BareMetalHost %s",
			credentialsName, resource.GetName())
	}

	return nil
}

// collectClusterDeploymentSecrets collects pull secret referenced by ClusterDeployment
func (s *MigrationSourceSyncer) collectClusterDeploymentSecrets(
	ctx context.Context,
	clusterName string,
	resource *unstructured.Unstructured,
	secretNames map[string]bool,
	referencedResources *[]unstructured.Unstructured,
) error {
	pullSecretName, found, err := unstructured.NestedString(
		resource.Object, "spec", "pullSecretRef", "name",
	)
	if err != nil {
		return fmt.Errorf("failed to get pullSecretRef: %w", err)
	}
	if !found || pullSecretName == "" {
		return nil
	}

	if secretNames[pullSecretName] {
		return nil
	}

	secret, err := s.getSecret(ctx, clusterName, pullSecretName)
	if err != nil {
		return fmt.Errorf("failed to get pull secret %s: %w", pullSecretName, err)
	}
	if secret != nil {
		*referencedResources = append(*referencedResources, *secret)
		secretNames[pullSecretName] = true
		log.Infof("collected pull secret %s for ClusterDeployment %s",
			pullSecretName, resource.GetName())
	}

	return nil
}

// collectImageClusterInstallConfigMaps collects extra manifest configmaps referenced by ImageClusterInstall
func (s *MigrationSourceSyncer) collectImageClusterInstallConfigMaps(
	ctx context.Context,
	clusterName string,
	resource *unstructured.Unstructured,
	configMapNames map[string]bool,
	referencedResources *[]unstructured.Unstructured,
) error {
	extraManifestsRefs, found, err := unstructured.NestedSlice(resource.Object, "spec", "extraManifestsRefs")
	if err != nil {
		return fmt.Errorf("failed to get extraManifestsRefs: %w", err)
	}
	if !found || len(extraManifestsRefs) == 0 {
		return nil
	}

	for _, ref := range extraManifestsRefs {
		refMap, ok := ref.(map[string]interface{})
		if !ok {
			log.Warnf("invalid extraManifestsRef format in ImageClusterInstall %s", resource.GetName())
			continue
		}
		configMapName, ok := refMap["name"].(string)
		if !ok || configMapName == "" {
			log.Warnf("missing or invalid name in extraManifestsRef in ImageClusterInstall %s", resource.GetName())
			continue
		}

		if configMapNames[configMapName] {
			continue
		}

		configMap, err := s.getConfigMap(ctx, clusterName, configMapName)
		if err != nil {
			log.Warnf("failed to get configmap %s for ImageClusterInstall %s: %v",
				configMapName, resource.GetName(), err)
			continue
		}
		if configMap != nil {
			*referencedResources = append(*referencedResources, *configMap)
			configMapNames[configMapName] = true
			log.Infof("collected configmap %s for ImageClusterInstall %s",
				configMapName, resource.GetName())
		}
	}

	return nil
}

// getSecret retrieves a secret from the cluster namespace and prepares it for migration
func (s *MigrationSourceSyncer) getSecret(
	ctx context.Context, namespace, secretName string,
) (*unstructured.Unstructured, error) {
	secret := &unstructured.Unstructured{}
	secret.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "",
		Version: "v1",
		Kind:    "Secret",
	})

	if err := s.client.Get(ctx, types.NamespacedName{
		Name:      secretName,
		Namespace: namespace,
	}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			log.Debugf("secret %s not found in namespace %s", secretName, namespace)
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get secret %s: %w", secretName, err)
	}

	// Clean metadata for migration
	s.cleanObjectMetadata(secret)

	return secret, nil
}

// getConfigMap retrieves a configmap from the cluster namespace and prepares it for migration
func (s *MigrationSourceSyncer) getConfigMap(
	ctx context.Context, namespace, configMapName string,
) (*unstructured.Unstructured, error) {
	configMap := &unstructured.Unstructured{}
	configMap.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "",
		Version: "v1",
		Kind:    "ConfigMap",
	})

	if err := s.client.Get(ctx, types.NamespacedName{
		Name:      configMapName,
		Namespace: namespace,
	}, configMap); err != nil {
		if apierrors.IsNotFound(err) {
			log.Debugf("configmap %s not found in namespace %s", configMapName, namespace)
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get configmap %s: %w", configMapName, err)
	}

	// Clean metadata for migration
	s.cleanObjectMetadata(configMap)

	return configMap, nil
}
