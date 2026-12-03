// Copyright (c) 2025 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package hubha

import (
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	addonv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stolostron/multicluster-global-hub/pkg/bundle/generic"
	"github.com/stolostron/multicluster-global-hub/pkg/constants"
	"github.com/stolostron/multicluster-global-hub/pkg/utils"
)

// hubHAReplicaSourceAnnotation is written by the standby, never copied from an incoming object.
const hubHAReplicaSourceAnnotation = "global-hub.open-cluster-management.io/hub-ha-replica-source"

// HubHAStandbySyncer receives ACM resources from active hub and applies them to standby hub
type HubHAStandbySyncer struct {
	client         client.Client
	resourceFilter *utils.HubHAResourceFilter

	mu sync.Mutex
	// pendingResyncSessions accumulates live object metadata per source and GVK until cleanup
	// after Complete succeeds. Partial ResyncMetadata frames must not trigger stale cleanup.
	pendingResyncSessions map[resyncInventoryKey]*resyncInventorySession

	suppressedCleanupDone atomic.Bool
}

type resyncInventoryKey struct {
	sourceHub string
	gvk       schema.GroupVersionKind
}

// resyncInventorySession tracks one inventory across size-split frames.
type resyncInventorySession struct {
	items     map[string]generic.ObjectMetadata
	beginSeen bool
}

func NewHubHAStandbySyncer(c client.Client) *HubHAStandbySyncer {
	return &HubHAStandbySyncer{
		client:                c,
		resourceFilter:        utils.NewHubHAResourceFilter(),
		pendingResyncSessions: make(map[resyncInventoryKey]*resyncInventorySession),
	}
}

// Sync processes CloudEvents containing Hub HA resources from active hub
func (s *HubHAStandbySyncer) Sync(ctx context.Context, evt *cloudevents.Event) error {
	// Only process Hub HA resource events
	if evt.Type() != constants.HubHAResourcesMsgKey {
		return nil
	}

	source := evt.Source()
	if source == "" || source == constants.CloudEventGlobalHubClusterName {
		log.Warnw("dropping Hub HA resource event with untrusted source", "source", source, "type", evt.Type())
		return nil
	}

	log.Infof("standby hub received Hub HA resources from active hub: %s", source)

	// Unmarshal the bundle
	bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
	if err := evt.DataAs(bundle); err != nil {
		return fmt.Errorf("failed to unmarshal Hub HA resource bundle: %w", err)
	}

	sourceHub := source
	var syncErrs []error

	// Filter suppressed metrics resources from all bundle slices before dispatching.
	bundle.Create = filterSuppressedObjects(bundle.Create, sourceHub)
	bundle.Update = filterSuppressedObjects(bundle.Update, sourceHub)
	bundle.Resync = filterSuppressedObjects(bundle.Resync, sourceHub)
	bundle.Delete = filterSuppressedMetadata(bundle.Delete, sourceHub)

	// Apply created resources
	for _, obj := range bundle.Create {
		if err := s.createResource(ctx, obj, sourceHub); err != nil {
			log.Errorf("failed to create resource %s/%s from active hub %s: %v",
				obj.GetNamespace(), obj.GetName(), sourceHub, err)
			syncErrs = append(syncErrs, err)
		}
	}

	// Apply updated resources
	for _, obj := range bundle.Update {
		if err := s.updateResource(ctx, obj, sourceHub); err != nil {
			log.Errorf("failed to update resource %s/%s from active hub %s: %v",
				obj.GetNamespace(), obj.GetName(), sourceHub, err)
			syncErrs = append(syncErrs, err)
		}
	}

	// Handle resync (same as create/update)
	for _, obj := range bundle.Resync {
		if err := s.updateResource(ctx, obj, sourceHub); err != nil {
			log.Errorf("failed to resync resource %s/%s from active hub %s: %v",
				obj.GetNamespace(), obj.GetName(), sourceHub, err)
			syncErrs = append(syncErrs, err)
		}
	}

	// Handle deleted resources
	for _, meta := range bundle.Delete {
		if err := s.deleteResource(ctx, &meta, sourceHub); err != nil {
			log.Errorf("failed to delete resource %s/%s from active hub %s: %v",
				meta.Namespace, meta.Name, sourceHub, err)
			syncErrs = append(syncErrs, err)
		}
	}

	// Handle resync metadata: accumulate inventory frames; cleanup only after Complete.
	if len(bundle.ResyncMetadata) > 0 {
		if err := s.handleResyncMetadata(ctx, bundle.ResyncMetadata, sourceHub); err != nil {
			log.Errorw("failed to handle resync metadata", "sourceHub", sourceHub, "error", err)
			syncErrs = append(syncErrs, err)
		}
	}

	// One-time cleanup of observability resources replicated before suppression was added.
	// Uses atomic.Bool instead of sync.Once so transient failures are retried on the next Sync.
	if !s.suppressedCleanupDone.Load() {
		if err := s.cleanupPreExistingSuppressedResources(ctx); err != nil {
			log.Errorw("failed to clean up pre-existing suppressed metrics resources", "error", err)
			syncErrs = append(syncErrs, err)
		} else {
			s.suppressedCleanupDone.Store(true)
		}
	}

	log.Infof("standby hub processed Hub HA bundle from %s: created=%d, updated=%d, "+
		"resynced=%d, deleted=%d, resync_metadata=%d",
		sourceHub, len(bundle.Create), len(bundle.Update), len(bundle.Resync), len(bundle.Delete),
		len(bundle.ResyncMetadata))

	if len(syncErrs) > 0 {
		return fmt.Errorf("failed to apply Hub HA bundle from %s: %w", sourceHub, stderrors.Join(syncErrs...))
	}

	return nil
}

func (s *HubHAStandbySyncer) createResource(ctx context.Context, obj *unstructured.Unstructured,
	sourceHub string,
) error {
	if shouldSkipHubHAResourceApply(obj) {
		log.Debugf("skipping Hub HA create for local cluster resource %s/%s (%s) from active hub %s",
			obj.GetNamespace(), obj.GetName(), obj.GetKind(), sourceHub)
		return nil
	}

	gvk := obj.GroupVersionKind()

	log.Infof("creating resource from active hub %s: %s/%s (%s)",
		sourceHub, obj.GetNamespace(), obj.GetName(), obj.GetKind())

	// The active hub's own local-cluster (and hubs imported into Global Hub) must not be
	// applied onto the standby: they collide with the standby's own local-cluster. Mirror
	// the stale-cleanup guard so apply and cleanup treat these topology clusters the same.
	if isTopologyManagedCluster(gvk, obj) {
		log.Debugw("skipping Hub HA apply for global-hub topology ManagedCluster", "name", obj.GetName())
		return nil
	}

	// Hub HA does not sync Namespace objects, so the target namespace may be absent on the
	// standby. Ensure it exists before applying the namespaced resource.
	if err := s.ensureNamespace(ctx, obj.GetNamespace()); err != nil {
		return err
	}

	// Clean ownerReferences to avoid permission issues
	// Owner resources may not exist on standby hub, and ownership will be
	// recreated by controllers on standby if needed
	obj.SetOwnerReferences(nil)

	// For ManagedCluster resources, set hubAcceptsClient to false
	// This prevents standby hub from accepting client connections while active hub is healthy
	if gvk.Group == clusterv1.GroupName && gvk.Kind == "ManagedCluster" {
		if err := s.setHubAcceptsClient(obj, false); err != nil {
			return fmt.Errorf("failed to set ManagedCluster hubAcceptsClient: %w", err)
		}
	}

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		existing := &unstructured.Unstructured{}
		existing.SetGroupVersionKind(gvk)
		if err := s.client.Get(ctx, client.ObjectKeyFromObject(obj), existing); !errors.IsNotFound(err) {
			return err // A Create event is a no-op if the object already exists.
		}
		setReplicaSource(obj, sourceHub)
		return s.client.Create(ctx, obj)
	})
	if err != nil {
		return fmt.Errorf("failed to create resource: %w", err)
	}

	log.Debugf("successfully handled create for resource %s/%s from active hub %s",
		obj.GetNamespace(), obj.GetName(), sourceHub)
	return nil
}

func (s *HubHAStandbySyncer) updateResource(ctx context.Context, obj *unstructured.Unstructured,
	sourceHub string,
) error {
	if shouldSkipHubHAResourceApply(obj) {
		log.Debugf("skipping Hub HA update for local cluster resource %s/%s (%s) from active hub %s",
			obj.GetNamespace(), obj.GetName(), obj.GetKind(), sourceHub)
		return nil
	}

	gvk := obj.GroupVersionKind()

	log.Debugf("updating resource from active hub %s: %s/%s (%s)",
		sourceHub, obj.GetNamespace(), obj.GetName(), obj.GetKind())

	// The active hub's own local-cluster (and hubs imported into Global Hub) must not be
	// applied onto the standby: they collide with the standby's own local-cluster. Mirror
	// the stale-cleanup guard so apply and cleanup treat these topology clusters the same.
	if isTopologyManagedCluster(gvk, obj) {
		log.Debugw("skipping Hub HA apply for global-hub topology ManagedCluster", "name", obj.GetName())
		return nil
	}

	// Hub HA does not sync Namespace objects, so the target namespace may be absent on the
	// standby. Ensure it exists before applying the namespaced resource.
	if err := s.ensureNamespace(ctx, obj.GetNamespace()); err != nil {
		return err
	}

	// Clean ownerReferences to avoid permission issues
	// Owner resources may not exist on standby hub, and ownership will be
	// recreated by controllers on standby if needed
	obj.SetOwnerReferences(nil)
	// Status is hub-local; including it in a full Update can fail ManagedCluster apply.
	unstructured.RemoveNestedField(obj.Object, "status")

	// For ManagedCluster resources, set hubAcceptsClient to false
	// This prevents standby hub from accepting client connections while active hub is healthy
	if gvk.Group == clusterv1.GroupName && gvk.Kind == "ManagedCluster" {
		if err := s.setHubAcceptsClient(obj, false); err != nil {
			return fmt.Errorf("failed to set ManagedCluster hubAcceptsClient: %w", err)
		}
	}

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		existing := &unstructured.Unstructured{}
		existing.SetGroupVersionKind(obj.GroupVersionKind())

		if err := s.client.Get(ctx, client.ObjectKeyFromObject(obj), existing); err != nil {
			if !errors.IsNotFound(err) {
				return err
			}
			setReplicaSource(obj, sourceHub)
			return s.client.Create(ctx, obj)
		}

		desired := obj
		if gvk.Group == groupAddonOCM && gvk.Kind == "ClusterManagementAddOn" {
			// Recompute the merge from the incoming object and latest standby copy on conflict.
			desired = obj.DeepCopy()
			if err := preserveHostedAddonPlacement(desired, existing); err != nil {
				return err
			}
		}

		// Preserve ownership recorded on the standby. Updating a pre-existing object
		// does not adopt it for cleanup, even if the incoming object has an annotation.
		setReplicaSource(desired, existing.GetAnnotations()[hubHAReplicaSourceAnnotation])
		// Preserve standby identity and controller-owned finalizers.
		desired.SetResourceVersion(existing.GetResourceVersion())
		desired.SetUID(existing.GetUID())
		desired.SetFinalizers(existing.GetFinalizers())

		return s.client.Update(ctx, desired)
	})
	if err != nil {
		return fmt.Errorf("failed to update resource: %w", err)
	}

	return nil
}

func setReplicaSource(obj *unstructured.Unstructured, sourceHub string) {
	annotations := obj.GetAnnotations()
	if sourceHub == "" {
		if _, marked := annotations[hubHAReplicaSourceAnnotation]; !marked {
			return
		}
		delete(annotations, hubHAReplicaSourceAnnotation)
	} else {
		if annotations == nil {
			annotations = make(map[string]string, 1)
		}
		annotations[hubHAReplicaSourceAnnotation] = sourceHub
	}
	obj.SetAnnotations(annotations)
}

// preserveHostedAddonPlacement keeps the standby's hosted workload namespace configuration
// in the same update that applies the active hub's ClusterManagementAddOn.
func preserveHostedAddonPlacement(desired, existing *unstructured.Unstructured) error {
	strategyPath := []string{"spec", "installStrategy"}
	placementPath := []string{"spec", "installStrategy", "placements"}
	strategyType, _, err := unstructured.NestedString(existing.Object, "spec", "installStrategy", "type")
	if err != nil || strategyType != addonv1beta1.AddonInstallStrategyPlacements {
		return err
	}

	namespace := utils.GetDefaultNamespace()
	isHostedPlacement := func(item interface{}) bool {
		placement, ok := item.(map[string]interface{})
		return ok && placement["namespace"] == namespace && placement["name"] == constants.GHHostedAddonPlacementName
	}
	local, _, err := unstructured.NestedSlice(existing.Object, placementPath...)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(local, isHostedPlacement)
	if i < 0 {
		return nil
	}

	strategy, _, err := unstructured.NestedMap(desired.Object, strategyPath...)
	if err != nil {
		return err
	}
	var placements []interface{}
	// An incoming Manual strategy has no active placements; do not activate its dormant entries.
	if strategy["type"] == addonv1beta1.AddonInstallStrategyPlacements && strategy["placements"] != nil {
		placements, _, err = unstructured.NestedSlice(strategy, "placements")
		if err != nil {
			return err
		}
	}
	if strategy == nil {
		strategy = map[string]interface{}{}
	}
	// OCM selects the last matching placement, so the standby's placement must come last.
	strategy["type"] = addonv1beta1.AddonInstallStrategyPlacements
	strategy["placements"] = append(slices.DeleteFunc(placements, isHostedPlacement), local[i])
	return unstructured.SetNestedMap(desired.Object, strategy, strategyPath...)
}

func (s *HubHAStandbySyncer) deleteResource(ctx context.Context, meta *generic.ObjectMetadata, sourceHub string,
	opts ...client.DeleteOption,
) error {
	log.Infof("deleting Hub HA resource from active hub %s: %s/%s (%s)",
		sourceHub, meta.Namespace, meta.Name, meta.Kind)

	// Validate GVK information
	if meta.Kind == "" {
		log.Warnf("cannot delete resource %s/%s - missing Kind in metadata", meta.Namespace, meta.Name)
		return fmt.Errorf("missing Kind in ObjectMetadata for %s/%s", meta.Namespace, meta.Name)
	}

	// Construct unstructured object for deletion
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   meta.Group,
		Version: meta.Version,
		Kind:    meta.Kind,
	})
	obj.SetNamespace(meta.Namespace)
	obj.SetName(meta.Name)

	// Delete the resource
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		return s.client.Delete(ctx, obj, opts...)
	})
	if err != nil {
		if errors.IsNotFound(err) {
			log.Debugf("resource %s/%s already deleted from standby hub", meta.Namespace, meta.Name)
			return nil
		}
		return fmt.Errorf("failed to delete resource: %w", err)
	}

	log.Infof("successfully deleted resource %s/%s from standby hub", meta.Namespace, meta.Name)
	return nil
}

// handleResyncMetadata processes inventory frames for a GVK.
// Frames may include InventoryBegin (start/reset session) and/or Complete (run stale cleanup).
// Markerless middle frames append to an existing session; without a session they are treated
// as a legacy single-shot inventory. The session is retained until cleanup succeeds so a
// retried Complete frame still has the full inventory. Complete without an observed
// InventoryBegin is ignored (not treated as an empty inventory).
func (s *HubHAStandbySyncer) handleResyncMetadata(
	ctx context.Context, metadata []generic.ObjectMetadata, sourceHub string,
) error {
	hasBegin := false
	hasComplete := false
	var gvk schema.GroupVersionKind
	for _, m := range metadata {
		if m.Kind != "" {
			gvk = schema.GroupVersionKind{Group: m.Group, Version: m.Version, Kind: m.Kind}
		}
		if m.InventoryBegin {
			hasBegin = true
		}
		if m.Complete {
			hasComplete = true
		}
	}

	if gvk.Kind == "" {
		log.Warnw("no valid GVK found in resync metadata", "sourceHub", sourceHub)
		return nil
	}
	key := resyncInventoryKey{sourceHub: sourceHub, gvk: gvk}

	s.mu.Lock()
	if s.pendingResyncSessions == nil {
		s.pendingResyncSessions = make(map[resyncInventoryKey]*resyncInventorySession)
	}
	session, sessionExists := s.pendingResyncSessions[key]

	// Markerless frame: append to an in-flight session, otherwise legacy single-shot cleanup.
	if !hasBegin && !hasComplete {
		if !sessionExists {
			s.mu.Unlock()
			return s.cleanupStaleResources(ctx, metadata, sourceHub)
		}
		s.appendInventoryEntries(session, metadata)
		s.mu.Unlock()
		return nil
	}

	if hasBegin {
		session = &resyncInventorySession{
			items:     make(map[string]generic.ObjectMetadata),
			beginSeen: true,
		}
		s.pendingResyncSessions[key] = session
		sessionExists = true
	}

	if !sessionExists {
		// Complete (or other markers) without an open session / InventoryBegin must not
		// run empty-inventory cleanup.
		s.mu.Unlock()
		if hasComplete {
			log.Warnw("ignoring ResyncMetadata Complete without InventoryBegin",
				"sourceHub", sourceHub, "gvk", gvk.String())
		}
		return nil
	}

	s.appendInventoryEntries(session, metadata)

	if !hasComplete {
		s.mu.Unlock()
		return nil
	}

	if !session.beginSeen {
		s.mu.Unlock()
		log.Warnw("ignoring ResyncMetadata Complete without InventoryBegin",
			"sourceHub", sourceHub, "gvk", gvk.String())
		return nil
	}

	// Copy inventory for cleanup; keep the session until cleanup succeeds so retries
	// of the Complete frame still see the full accumulated set.
	full := make([]generic.ObjectMetadata, 0, len(session.items)+1)
	for _, m := range session.items {
		full = append(full, m)
	}
	full = append(full, generic.ObjectMetadata{
		Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind,
	})
	s.mu.Unlock()

	if err := s.cleanupStaleResources(ctx, full, sourceHub); err != nil {
		return err
	}

	s.mu.Lock()
	if s.pendingResyncSessions[key] == session {
		delete(s.pendingResyncSessions, key)
	}
	s.mu.Unlock()
	return nil
}

func (s *HubHAStandbySyncer) appendInventoryEntries(
	session *resyncInventorySession, metadata []generic.ObjectMetadata,
) {
	for _, m := range metadata {
		if m.InventoryBegin || m.Complete || m.Name == "" {
			continue
		}
		session.items[m.Key()] = m
	}
}

// cleanupStaleResources deletes replicas of the source hub that are not in its inventory.
// Unmarked objects, including copies from older versions, cannot be distinguished from
// standby-local resources and must not be deleted by inventory cleanup.
func (s *HubHAStandbySyncer) cleanupStaleResources(
	ctx context.Context, metadata []generic.ObjectMetadata, sourceHub string,
) error {
	activeKeys := make(map[string]bool, len(metadata))
	var gvk schema.GroupVersionKind
	for _, m := range metadata {
		if m.Kind == "" {
			continue
		}
		if gvk.Kind == "" {
			gvk = schema.GroupVersionKind{Group: m.Group, Version: m.Version, Kind: m.Kind}
		}
		if m.InventoryBegin || m.Complete || m.Name == "" {
			continue
		}
		activeKeys[m.Key()] = true
	}

	if gvk.Kind == "" {
		log.Warnw("no valid GVK found in resync metadata", "sourceHub", sourceHub)
		return nil
	}

	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind + "List",
	})
	if err := s.client.List(ctx, list); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("failed to list %s for stale cleanup: %w", gvk, err)
	}

	var deleteErrs []error
	for i := range list.Items {
		obj := &list.Items[i]
		if obj.GetAnnotations()[hubHAReplicaSourceAnnotation] != sourceHub {
			continue
		}
		if s.resourceFilter != nil && !s.resourceFilter.ShouldSyncResource(obj, gvk) {
			continue
		}
		// Global Hub standby also hosts topology ManagedClusters (imported hubs,
		// local-cluster). Those are not copies of the active regional hub inventory
		// and must not be deleted by ResyncMetadata stale cleanup.
		if isTopologyManagedCluster(gvk, obj) {
			log.Debugf("skipping Hub HA stale cleanup for global-hub topology ManagedCluster %s",
				obj.GetName())
			continue
		}
		// The operator-owned global binding is local to the standby and required by
		// the hosted add-on placement. The active inventory may not include it.
		if gvk.Group == groupClusterOCM && gvk.Kind == "ManagedClusterSetBinding" &&
			obj.GetName() == "global" &&
			obj.GetLabels()[constants.GlobalHubOwnerLabelKey] == constants.GHOperatorOwnerLabelVal {
			continue
		}
		key := generic.ObjectMetadata{
			Namespace: obj.GetNamespace(),
			Name:      obj.GetName(),
			Group:     gvk.Group,
			Version:   gvk.Version,
			Kind:      gvk.Kind,
		}.Key()
		if activeKeys[key] {
			continue
		}
		objMeta := generic.ObjectMetadata{
			Namespace: obj.GetNamespace(),
			Name:      obj.GetName(),
			Group:     gvk.Group,
			Version:   gvk.Version,
			Kind:      gvk.Kind,
		}
		// Delete only the version whose ownership we checked, not a changed or recreated object.
		uid, rv := obj.GetUID(), obj.GetResourceVersion()
		if err := s.deleteResource(ctx, &objMeta, sourceHub, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
			log.Errorw("failed to delete stale resource",
				"namespace", obj.GetNamespace(), "name", obj.GetName(),
				"kind", gvk.Kind, "error", err)
			deleteErrs = append(deleteErrs, fmt.Errorf("failed to delete stale %s/%s (%s): %w",
				obj.GetNamespace(), obj.GetName(), gvk.Kind, err))
		}
	}
	if len(deleteErrs) > 0 {
		return stderrors.Join(deleteErrs...)
	}
	return nil
}

// ensureNamespace makes sure a namespaced resource's namespace exists on the standby hub
// before the resource is applied. Hub HA does not sync Namespace objects, so per-cluster and
// application namespaces present on the active hub may be absent on the standby, which would
// otherwise fail the apply with `namespaces "X" not found`. Cluster-scoped resources (empty
// namespace) are a no-op.
func (s *HubHAStandbySyncer) ensureNamespace(ctx context.Context, namespace string) error {
	if namespace == "" {
		return nil
	}
	ns := &unstructured.Unstructured{}
	ns.SetAPIVersion("v1")
	ns.SetKind("Namespace")
	ns.SetName(namespace)

	// Fast path: the namespace almost always already exists in steady state, so read it first
	// (served from the manager cache) to avoid issuing a write per applied resource.
	if err := s.client.Get(ctx, client.ObjectKey{Name: namespace}, ns); err == nil {
		return nil
	} else if !errors.IsNotFound(err) {
		return fmt.Errorf("failed to get namespace %q: %w", namespace, err)
	}

	if err := s.client.Create(ctx, ns); err != nil && !errors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to ensure namespace %q: %w", namespace, err)
	}
	return nil
}

// setHubAcceptsClient sets ManagedCluster.Spec.HubAcceptsClient field
// For Hub HA failover:
// - false when active hub is healthy (normal state - standby should not accept clients)
// - true when active hub becomes inactive (failover state - standby should accept clients)
func (s *HubHAStandbySyncer) setHubAcceptsClient(obj *unstructured.Unstructured, hubAcceptsClient bool) error {
	// Only process ManagedCluster resources
	gvk := obj.GroupVersionKind()
	if gvk.Group != clusterv1.GroupName || gvk.Kind != "ManagedCluster" {
		return nil
	}

	if err := unstructured.SetNestedField(obj.Object, hubAcceptsClient, "spec", "hubAcceptsClient"); err != nil {
		return fmt.Errorf("failed to set hubAcceptsClient: %w", err)
	}

	log.Debugf("adjusted ManagedCluster %s hubAcceptsClient to %v", obj.GetName(), hubAcceptsClient)
	return nil
}

func shouldSkipHubHAResourceApply(obj *unstructured.Unstructured) bool {
	gvk := obj.GroupVersionKind()
	if gvk.Group == clusterv1.GroupName && gvk.Kind == "ManagedCluster" {
		return utils.IsLocalManagedCluster(obj)
	}
	return false
}

// suppressedMetricsGVKs is the single source of truth for observability GVKs that must
// not exist on the standby hub. Both shouldSuppressMetricsResource and the one-time
// cleanup use this list.
var suppressedMetricsGVKs = []schema.GroupVersionKind{
	{Group: groupObservabilityOCM, Version: "v1beta2", Kind: "MultiClusterObservability"},
	{Group: groupObservabilityOCM, Version: "v1beta1", Kind: "ObservabilityAddon"},
	{Group: groupObservatorium, Version: "v1alpha1", Kind: "Observatorium"},
}

// shouldSuppressMetricsResource returns true for observability resources that must not be
// applied to the standby hub. Suppressing these prevents the standby hub from reporting
// metrics to Thanos object storage, which would produce duplicate data.
func shouldSuppressMetricsResource(gvk schema.GroupVersionKind) bool {
	for _, suppressed := range suppressedMetricsGVKs {
		if gvk.Group == suppressed.Group && gvk.Kind == suppressed.Kind {
			return true
		}
	}
	return false
}

// filterSuppressedObjects removes suppressed metrics resources from a slice of objects.
func filterSuppressedObjects(objects []*unstructured.Unstructured, sourceHub string) []*unstructured.Unstructured {
	filtered := objects[:0]
	for _, obj := range objects {
		gvk := obj.GroupVersionKind()
		if shouldSuppressMetricsResource(gvk) {
			log.Infow("suppressing metrics resource on standby hub",
				"namespace", obj.GetNamespace(), "name", obj.GetName(), "kind", gvk.Kind, "sourceHub", sourceHub)
			continue
		}
		filtered = append(filtered, obj)
	}
	return filtered
}

// filterSuppressedMetadata removes suppressed metrics resources from a slice of metadata.
func filterSuppressedMetadata(metadata []generic.ObjectMetadata, sourceHub string) []generic.ObjectMetadata {
	filtered := metadata[:0]
	for _, m := range metadata {
		gvk := schema.GroupVersionKind{Group: m.Group, Version: m.Version, Kind: m.Kind}
		if shouldSuppressMetricsResource(gvk) {
			log.Infow("suppressing delete of metrics resource on standby hub",
				"namespace", m.Namespace, "name", m.Name, "kind", gvk.Kind, "sourceHub", sourceHub)
			continue
		}
		filtered = append(filtered, m)
	}
	return filtered
}

// cleanupPreExistingSuppressedResources removes observability resources that were
// replicated to the standby hub before suppression was introduced.
func (s *HubHAStandbySyncer) cleanupPreExistingSuppressedResources(ctx context.Context) error {
	var errs []error
	for _, gvk := range suppressedMetricsGVKs {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(schema.GroupVersionKind{
			Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind + "List",
		})
		if err := s.client.List(ctx, list); err != nil {
			if meta.IsNoMatchError(err) {
				continue
			}
			errs = append(errs, fmt.Errorf("failed to list pre-existing %s: %w", gvk, err))
			continue
		}
		for i := range list.Items {
			obj := &list.Items[i]
			log.Infow("removing pre-existing suppressed metrics resource from standby hub",
				"namespace", obj.GetNamespace(), "name", obj.GetName(), "kind", gvk.Kind)
			if err := s.client.Delete(ctx, obj); err != nil {
				if !errors.IsNotFound(err) {
					errs = append(errs, fmt.Errorf("failed to delete pre-existing %s %s/%s: %w",
						gvk.Kind, obj.GetNamespace(), obj.GetName(), err))
				}
			}
		}
	}
	if len(errs) > 0 {
		return stderrors.Join(errs...)
	}
	return nil
}
