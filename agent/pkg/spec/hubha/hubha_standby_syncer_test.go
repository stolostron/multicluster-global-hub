// Copyright (c) 2025 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package hubha

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stolostron/multicluster-global-hub/pkg/bundle/generic"
	"github.com/stolostron/multicluster-global-hub/pkg/constants"
)

const (
	testCMName                    = "test-cm"
	existingCMName                = "existing-cm"
	newValue                      = "new-value"
	managedClusterAPIVersion      = "cluster.open-cluster-management.io/v1"
	errFailedToGetCreatedResource = "Failed to get created resource: %v"
	errUpdateResource             = "updateResource() error = %v"
)

func TestNewHubHAStandbySyncer(t *testing.T) {
	scheme := runtime.NewScheme()
	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	syncer := NewHubHAStandbySyncer(client)

	if syncer == nil {
		t.Error("NewHubHAStandbySyncer() returned nil")
	} else {
		if syncer.client == nil {
			t.Error("HubHAStandbySyncer client is nil")
		}
	}
}

func TestHubHAStandbySyncer_Sync_WrongEventType(t *testing.T) {
	scheme := runtime.NewScheme()
	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	syncer := NewHubHAStandbySyncer(client)

	// Create event with wrong type
	evt := cloudevents.NewEvent()
	evt.SetType("WrongType")
	evt.SetSource("hub1")

	ctx := context.Background()
	err := syncer.Sync(ctx, &evt)
	// Should not return error for wrong event type, just ignore it
	if err != nil {
		t.Errorf("Sync() with wrong event type should not error, got: %v", err)
	}
}

func TestHubHAStandbySyncer_Sync_RejectsInvalidBundle(t *testing.T) {
	scheme := runtime.NewScheme()
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	syncer := NewHubHAStandbySyncer(client)
	ctx := context.Background()

	evt := cloudevents.NewEvent()
	evt.SetType(constants.HubHAResourcesMsgKey)
	evt.SetSource("hub1")
	_ = evt.SetData(cloudevents.ApplicationJSON, []byte("not-json"))

	if err := syncer.Sync(ctx, &evt); err == nil {
		t.Fatal("expected invalid bundle data to return an error")
	}
}

func TestHubHAStandbySyncer_DeleteResource_MissingKind(t *testing.T) {
	scheme := runtime.NewScheme()
	syncer := NewHubHAStandbySyncer(fake.NewClientBuilder().WithScheme(scheme).Build())

	meta := &generic.ObjectMetadata{
		Name:      testCMName,
		Namespace: "default",
	}
	err := syncer.deleteResource(context.Background(), meta, "hub1")
	if err == nil {
		t.Fatal("expected missing kind to return an error")
	}
}

func TestHubHAStandbySyncer_DeleteResource_NotFound(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	syncer := NewHubHAStandbySyncer(fake.NewClientBuilder().WithScheme(scheme).Build())

	meta := &generic.ObjectMetadata{
		Name:      "missing-cm",
		Namespace: "default",
		Group:     "",
		Version:   "v1",
		Kind:      "ConfigMap",
	}
	if err := syncer.deleteResource(context.Background(), meta, "hub1"); err != nil {
		t.Fatalf("deleting missing resource should succeed, got %v", err)
	}
}

func TestHubHAStandbySyncer_Sync_RejectsUntrustedSource(t *testing.T) {
	scheme := runtime.NewScheme()
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	syncer := NewHubHAStandbySyncer(client)
	ctx := context.Background()

	emptySource := cloudevents.NewEvent()
	emptySource.SetType(constants.HubHAResourcesMsgKey)
	emptySource.SetSource("")
	if err := syncer.Sync(ctx, &emptySource); err != nil {
		t.Fatalf("Sync() with empty source should drop event without error, got: %v", err)
	}

	managerSource := cloudevents.NewEvent()
	managerSource.SetType(constants.HubHAResourcesMsgKey)
	managerSource.SetSource(constants.CloudEventGlobalHubClusterName)
	if err := syncer.Sync(ctx, &managerSource); err != nil {
		t.Fatalf("Sync() with global-hub source should drop event without error, got: %v", err)
	}
}

func TestHubHAStandbySyncer_CreateResource(t *testing.T) {
	scheme := runtime.NewScheme()
	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	syncer := NewHubHAStandbySyncer(client)

	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      testCMName,
				"namespace": "default",
			},
			"data": map[string]interface{}{
				"key": "value",
			},
		},
	}

	obj.SetAnnotations(map[string]string{hubHAReplicaSourceAnnotation: "incoming-hub"})
	ctx := context.Background()
	err := syncer.createResource(ctx, obj, "hub1")
	if err != nil {
		t.Errorf("createResource() error = %v", err)
	}

	// Verify resource was created
	created := &unstructured.Unstructured{}
	created.SetGroupVersionKind(obj.GroupVersionKind())
	err = client.Get(ctx, types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, created)
	if err != nil {
		t.Errorf(errFailedToGetCreatedResource, err)
	}

	if created.GetName() != testCMName {
		t.Errorf("Created resource name = %s, want %s", created.GetName(), testCMName)
	}
	if source := created.GetAnnotations()[hubHAReplicaSourceAnnotation]; source != "hub1" {
		t.Errorf("created replica source = %q, want hub1", source)
	}
}

func TestHubHAStandbySyncer_UpdateResource(t *testing.T) {
	scheme := runtime.NewScheme()

	// Create existing resource
	existing := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      testCMName,
				"namespace": "default",
			},
			"data": map[string]interface{}{
				"key": "old-value",
			},
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(existing).
		Build()

	syncer := NewHubHAStandbySyncer(client)

	// Update with new data
	updated := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      testCMName,
				"namespace": "default",
			},
			"data": map[string]interface{}{
				"key": newValue,
			},
		},
	}

	updated.SetAnnotations(map[string]string{hubHAReplicaSourceAnnotation: "incoming-hub", "kept": "annotation"})
	ctx := context.Background()
	err := syncer.updateResource(ctx, updated, "hub1")
	if err != nil {
		t.Errorf(errUpdateResource, err)
	}

	// Verify resource was updated
	result := &unstructured.Unstructured{}
	result.SetGroupVersionKind(updated.GroupVersionKind())
	err = client.Get(ctx, types.NamespacedName{Name: updated.GetName(), Namespace: updated.GetNamespace()}, result)
	if err != nil {
		t.Errorf("Failed to get updated resource: %v", err)
	}

	data, found, err := unstructured.NestedString(result.Object, "data", "key")
	if err != nil || !found {
		t.Errorf("Failed to get data.key from updated resource")
	}
	if data != newValue {
		t.Errorf("Updated resource data = %s, want %s", data, newValue)
	}
	if annotations := result.GetAnnotations(); annotations[hubHAReplicaSourceAnnotation] != "" || annotations["kept"] != "annotation" {
		t.Errorf("update must not adopt an unmarked object and must preserve incoming user annotations: %v", annotations)
	}

	result.SetAnnotations(map[string]string{hubHAReplicaSourceAnnotation: "replica-hub"})
	if err := client.Update(ctx, result); err != nil {
		t.Fatal(err)
	}
	if err := syncer.updateResource(ctx, updated, "hub1"); err != nil {
		t.Fatal(err)
	}
	if err := client.Get(ctx, types.NamespacedName{Name: testCMName, Namespace: "default"}, result); err != nil {
		t.Fatal(err)
	}
	if source := result.GetAnnotations()[hubHAReplicaSourceAnnotation]; source != "replica-hub" {
		t.Errorf("update changed replica source to %q, want replica-hub", source)
	}
}

func TestHubHAStandbySyncer_PreservesHostedAddonPlacement(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "custom-global-hub")
	regionalPlacement := map[string]interface{}{"name": "global", "namespace": "open-cluster-management-global-set"}
	hostedPlacement := map[string]interface{}{
		"name":      "non-default-cluster",
		"namespace": "custom-global-hub",
		"configs": []interface{}{map[string]interface{}{
			"group": groupAddonOCM, "resource": "addondeploymentconfigs",
			"name": "global-hub", "namespace": "custom-global-hub",
		}},
	}
	incomingHostedPlacement := map[string]interface{}{"name": "non-default-cluster", "namespace": "custom-global-hub"}
	otherPlacement := map[string]interface{}{"name": "non-default-cluster", "namespace": "regional-addons"}

	newAddon := func(strategy string, placements ...interface{}) *unstructured.Unstructured {
		installStrategy := map[string]interface{}{"type": strategy}
		if len(placements) > 0 {
			installStrategy["placements"] = placements
		}
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": groupAddonOCM + "/v1beta1",
			"kind":       "ClusterManagementAddOn",
			"metadata":   map[string]interface{}{"name": "work-manager"},
			"spec":       map[string]interface{}{"installStrategy": installStrategy},
		}}
	}

	for _, tc := range []struct {
		name     string
		existing *unstructured.Unstructured
		incoming *unstructured.Unstructured
		want     *unstructured.Unstructured
		resync   bool
	}{
		{
			name:     "update preserves hosted placement after regional default",
			existing: newAddon("Placements", hostedPlacement),
			incoming: newAddon("Placements", regionalPlacement),
			want:     newAddon("Placements", regionalPlacement, hostedPlacement),
		},
		{
			name:     "resync replaces same placement reference and retains precedence",
			existing: newAddon("Placements", hostedPlacement),
			incoming: newAddon("Placements", incomingHostedPlacement, regionalPlacement, otherPlacement),
			want:     newAddon("Placements", regionalPlacement, otherPlacement, hostedPlacement),
			resync:   true,
		},
		{
			name:     "manual strategy keeps hosted placement without activating dormant placements",
			existing: newAddon("Placements", hostedPlacement),
			incoming: newAddon("Manual", regionalPlacement),
			want:     newAddon("Placements", hostedPlacement),
		},
		{
			name:     "no local placement keeps incoming strategy unchanged",
			existing: newAddon("Placements", regionalPlacement, otherPlacement),
			incoming: newAddon("Manual"),
			want:     newAddon("Manual"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cl := fake.NewClientBuilder().WithObjects(tc.existing).Build()
			syncer := NewHubHAStandbySyncer(cl)
			bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
			if tc.resync {
				bundle.Resync = []*unstructured.Unstructured{tc.incoming}
			} else {
				bundle.Update = []*unstructured.Unstructured{tc.incoming}
			}
			evt := cloudevents.NewEvent()
			evt.SetType(constants.HubHAResourcesMsgKey)
			evt.SetSource("hub1")
			if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
				t.Fatal(err)
			}
			if err := syncer.Sync(ctx, &evt); err != nil {
				t.Fatal(err)
			}
			got := &unstructured.Unstructured{}
			got.SetGroupVersionKind(tc.existing.GroupVersionKind())
			if err := cl.Get(ctx, client.ObjectKeyFromObject(tc.existing), got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Object["spec"], tc.want.Object["spec"]) {
				t.Errorf("synced spec = %#v, want %#v", got.Object["spec"], tc.want.Object["spec"])
			}
		})
	}
}

func TestHubHAStandbySyncer_UpdateResource_CreateIfNotExists(t *testing.T) {
	scheme := runtime.NewScheme()
	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	syncer := NewHubHAStandbySyncer(client)

	// Try to update a non-existent resource
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      testCMName,
				"namespace": "default",
			},
			"data": map[string]interface{}{
				"key": "value",
			},
		},
	}

	ctx := context.Background()
	err := syncer.updateResource(ctx, obj, "hub1")
	if err != nil {
		t.Errorf(errUpdateResource, err)
	}

	// Verify resource was created
	created := &unstructured.Unstructured{}
	created.SetGroupVersionKind(obj.GroupVersionKind())
	err = client.Get(ctx, types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, created)
	if err != nil {
		t.Errorf(errFailedToGetCreatedResource, err)
	}
	if source := created.GetAnnotations()[hubHAReplicaSourceAnnotation]; source != "hub1" {
		t.Errorf("created replica source = %q, want hub1", source)
	}
}

func TestHubHAStandbySyncer_Sync_FullBundle(t *testing.T) {
	scheme := runtime.NewScheme()

	// Create existing resource to be updated
	existing := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      existingCMName,
				"namespace": "default",
			},
			"data": map[string]interface{}{
				"key": "old-value",
			},
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(existing).
		Build()

	syncer := NewHubHAStandbySyncer(client)

	// Create bundle with create, update, and resync
	bundle := generic.NewGenericBundle[*unstructured.Unstructured]()

	// Add create
	bundle.Create = []*unstructured.Unstructured{
		{
			Object: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata": map[string]interface{}{
					"name":      "new-cm",
					"namespace": "default",
				},
				"data": map[string]interface{}{
					"key": "value",
				},
			},
		},
	}

	// Add update
	bundle.Update = []*unstructured.Unstructured{
		{
			Object: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata": map[string]interface{}{
					"name":      existingCMName,
					"namespace": "default",
				},
				"data": map[string]interface{}{
					"key": "updated-value",
				},
			},
		},
	}

	// Add resync
	bundle.Resync = []*unstructured.Unstructured{
		{
			Object: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata": map[string]interface{}{
					"name":      "resync-cm",
					"namespace": "default",
				},
				"data": map[string]interface{}{
					"key": "resync-value",
				},
			},
		},
	}

	// Create CloudEvent
	evt := cloudevents.NewEvent()
	evt.SetType(constants.HubHAResourcesMsgKey)
	evt.SetSource("hub1")
	if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
		t.Errorf("SetData() error = %v", err)
	}

	ctx := context.Background()
	if err := syncer.Sync(ctx, &evt); err != nil {
		t.Errorf("Sync() error = %v", err)
	}

	// Verify created resource
	newCM := &unstructured.Unstructured{}
	newCM.SetGroupVersionKind(bundle.Create[0].GroupVersionKind())
	if err := client.Get(ctx, types.NamespacedName{Name: "new-cm", Namespace: "default"}, newCM); err != nil {
		t.Errorf("Failed to get created resource: %v", err)
	}

	// Verify updated resource
	updatedCM := &unstructured.Unstructured{}
	updatedCM.SetGroupVersionKind(bundle.Update[0].GroupVersionKind())
	if err := client.Get(ctx, types.NamespacedName{Name: existingCMName, Namespace: "default"}, updatedCM); err != nil {
		t.Errorf("Failed to get updated resource: %v", err)
	}
	data, _, _ := unstructured.NestedString(updatedCM.Object, "data", "key")
	if data != "updated-value" {
		t.Errorf("Updated resource data = %s, want updated-value", data)
	}

	// Verify resynced resource
	resyncCM := &unstructured.Unstructured{}
	resyncCM.SetGroupVersionKind(bundle.Resync[0].GroupVersionKind())
	if err := client.Get(ctx, types.NamespacedName{Name: "resync-cm", Namespace: "default"}, resyncCM); err != nil {
		t.Errorf("Failed to get resynced resource: %v", err)
	}
}

func TestHubHAStandbySyncer_DeleteResource(t *testing.T) {
	// Test deletion of resources using GVK information in ObjectMetadata
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	// Create a ConfigMap to be deleted
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testCMName,
			Namespace: "default",
		},
		Data: map[string]string{
			"key": "value",
		},
	}

	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()
	syncer := NewHubHAStandbySyncer(client)

	meta := &generic.ObjectMetadata{
		Name:      testCMName,
		Namespace: "default",
		ID:        "test-id",
		Group:     "",
		Version:   "v1",
		Kind:      "ConfigMap",
	}

	ctx := context.Background()
	err := syncer.deleteResource(ctx, meta, "hub1")
	if err != nil {
		t.Errorf("deleteResource() error = %v", err)
	}

	// Verify the resource was actually deleted
	verifyDeleted := &corev1.ConfigMap{}
	err = client.Get(ctx, types.NamespacedName{Name: testCMName, Namespace: "default"}, verifyDeleted)
	if err == nil {
		t.Errorf("expected resource to be deleted, but it still exists")
	}
	if !errors.IsNotFound(err) {
		t.Errorf("expected NotFound error, got %v", err)
	}
}

func TestHubHAStandbySyncer_UpdateResource_CleansOwnerReferences(t *testing.T) {
	// Test that ownerReferences are cleaned to avoid permission issues
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	syncer := NewHubHAStandbySyncer(client)

	// Create resource with ownerReferences
	cmWithOwner := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      testCMName,
				"namespace": "default",
				"ownerReferences": []interface{}{
					map[string]interface{}{
						"apiVersion":         "v1",
						"kind":               "Pod",
						"name":               "owner-pod",
						"uid":                "12345",
						"blockOwnerDeletion": true,
					},
				},
			},
			"data": map[string]interface{}{
				"key": "value",
			},
		},
	}

	ctx := context.Background()
	err := syncer.updateResource(ctx, cmWithOwner, "hub1")
	if err != nil {
		t.Errorf(errUpdateResource, err)
	}

	// Verify resource was created without ownerReferences
	result := &unstructured.Unstructured{}
	result.SetGroupVersionKind(cmWithOwner.GroupVersionKind())
	err = client.Get(ctx, types.NamespacedName{Name: testCMName, Namespace: "default"}, result)
	if err != nil {
		t.Errorf("Failed to get resource: %v", err)
	}

	ownerRefs := result.GetOwnerReferences()
	if len(ownerRefs) != 0 {
		t.Errorf("Expected ownerReferences to be cleaned, but got %v", ownerRefs)
	}
}

func TestHubHAStandbySyncer_CreateManagedCluster_SetsHubAcceptsClient(t *testing.T) {
	// Test that when creating ManagedCluster via Hub HA sync,
	// hubAcceptsClient is set to false (standby should not accept clients)
	scheme := runtime.NewScheme()

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	syncer := NewHubHAStandbySyncer(client)

	// Create ManagedCluster resource
	managedCluster := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": managedClusterAPIVersion,
			"kind":       "ManagedCluster",
			"metadata": map[string]interface{}{
				"name": "cluster1",
			},
			"spec": map[string]interface{}{
				"hubAcceptsClient": true, // Should be overridden to false
			},
		},
	}

	ctx := context.Background()
	err := syncer.createResource(ctx, managedCluster, "hub1")
	if err != nil {
		t.Errorf("createResource() error = %v", err)
	}

	// Verify ManagedCluster was created with hubAcceptsClient=false
	result := &unstructured.Unstructured{}
	result.SetGroupVersionKind(managedCluster.GroupVersionKind())
	err = client.Get(ctx, types.NamespacedName{Name: "cluster1"}, result)
	if err != nil {
		t.Errorf("Failed to get created ManagedCluster: %v", err)
	}

	hubAcceptsClient, found, err := unstructured.NestedBool(result.Object, "spec", "hubAcceptsClient")
	if err != nil || !found {
		t.Errorf("Failed to get spec.hubAcceptsClient from ManagedCluster")
	}
	if hubAcceptsClient != false {
		t.Errorf("ManagedCluster hubAcceptsClient = %v, want false", hubAcceptsClient)
	}
}

func TestHubHAStandbySyncer_UpdateManagedCluster_SetsHubAcceptsClient(t *testing.T) {
	// Test that when updating ManagedCluster via Hub HA sync,
	// hubAcceptsClient is set to false (standby should not accept clients)
	scheme := runtime.NewScheme()

	// Create existing ManagedCluster with hubAcceptsClient=true
	existing := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": managedClusterAPIVersion,
			"kind":       "ManagedCluster",
			"metadata": map[string]interface{}{
				"name": "cluster1",
			},
			"spec": map[string]interface{}{
				"hubAcceptsClient": true,
			},
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(existing).
		Build()

	syncer := NewHubHAStandbySyncer(client)

	// Update with new labels but hubAcceptsClient still true
	updated := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": managedClusterAPIVersion,
			"kind":       "ManagedCluster",
			"metadata": map[string]interface{}{
				"name": "cluster1",
				"labels": map[string]interface{}{
					"new-label": newValue,
				},
			},
			"spec": map[string]interface{}{
				"hubAcceptsClient": true, // Should be overridden to false
			},
		},
	}

	ctx := context.Background()
	err := syncer.updateResource(ctx, updated, "hub1")
	if err != nil {
		t.Errorf(errUpdateResource, err)
	}

	// Verify ManagedCluster was updated with hubAcceptsClient=false
	result := &unstructured.Unstructured{}
	result.SetGroupVersionKind(updated.GroupVersionKind())
	err = client.Get(ctx, types.NamespacedName{Name: "cluster1"}, result)
	if err != nil {
		t.Errorf("Failed to get updated ManagedCluster: %v", err)
	}

	hubAcceptsClient, found, err := unstructured.NestedBool(result.Object, "spec", "hubAcceptsClient")
	if err != nil || !found {
		t.Errorf("Failed to get spec.hubAcceptsClient from ManagedCluster")
	}
	if hubAcceptsClient != false {
		t.Errorf("ManagedCluster hubAcceptsClient = %v, want false", hubAcceptsClient)
	}

	// Verify labels were still updated
	labels, found, err := unstructured.NestedStringMap(result.Object, "metadata", "labels")
	if err != nil || !found {
		t.Errorf("Failed to get labels from ManagedCluster")
	}
	if labels["new-label"] != newValue {
		t.Errorf("Labels not updated correctly, got %v", labels)
	}
}

// Regression for e2e: ManagedCluster updates from active still carry status, and standby
// already has controller finalizers. Apply must succeed and sync labels/spec.
func TestHubHAStandbySyncer_UpdateManagedCluster_AppliesLabelsWithStatusAndFinalizers(t *testing.T) {
	scheme := runtime.NewScheme()

	existing := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": managedClusterAPIVersion,
			"kind":       "ManagedCluster",
			"metadata": map[string]interface{}{
				"name": "hubha-test-cluster",
				"labels": map[string]interface{}{
					"env": "test",
				},
				"finalizers": []interface{}{
					"cluster.open-cluster-management.io/api-resource-cleanup",
				},
			},
			"spec": map[string]interface{}{
				"hubAcceptsClient": false,
				"managedClusterClientConfigs": []interface{}{
					map[string]interface{}{
						"url": "https://test-cluster-v1.example.com:6443",
					},
				},
			},
			"status": map[string]interface{}{
				"version": map[string]interface{}{"kubernetes": "v1.28.0"},
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	syncer := NewHubHAStandbySyncer(cl)

	updated := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": managedClusterAPIVersion,
			"kind":       "ManagedCluster",
			"metadata": map[string]interface{}{
				"name": "hubha-test-cluster",
				"labels": map[string]interface{}{
					"env": "production",
				},
			},
			"spec": map[string]interface{}{
				"hubAcceptsClient": true,
				"managedClusterClientConfigs": []interface{}{
					map[string]interface{}{
						"url": "https://test-cluster-v2.example.com:6443",
					},
				},
			},
			"status": map[string]interface{}{
				"version": map[string]interface{}{"kubernetes": "v1.29.0"},
			},
		},
	}

	ctx := context.Background()
	if err := syncer.updateResource(ctx, updated, "hub1"); err != nil {
		t.Fatalf(errUpdateResource, err)
	}

	result := &unstructured.Unstructured{}
	result.SetGroupVersionKind(updated.GroupVersionKind())
	if err := cl.Get(ctx, types.NamespacedName{Name: "hubha-test-cluster"}, result); err != nil {
		t.Fatalf("Failed to get updated ManagedCluster: %v", err)
	}

	if result.GetLabels()["env"] != "production" {
		t.Errorf("label env = %q, want production", result.GetLabels()["env"])
	}

	hubAcceptsClient, found, err := unstructured.NestedBool(result.Object, "spec", "hubAcceptsClient")
	if err != nil || !found || hubAcceptsClient {
		t.Errorf("hubAcceptsClient = %v (found=%v err=%v), want false", hubAcceptsClient, found, err)
	}

	configs, found, err := unstructured.NestedSlice(result.Object, "spec", "managedClusterClientConfigs")
	if err != nil || !found || len(configs) == 0 {
		t.Fatalf("Failed to get client configs: found=%v len=%d err=%v", found, len(configs), err)
	}
	cfg, ok := configs[0].(map[string]interface{})
	if !ok {
		t.Fatalf("client config[0] type = %T, want map", configs[0])
	}
	if url, _ := cfg["url"].(string); url != "https://test-cluster-v2.example.com:6443" {
		t.Errorf("URL = %q, want v2 URL", url)
	}

	finalizers := result.GetFinalizers()
	if len(finalizers) != 1 || finalizers[0] != "cluster.open-cluster-management.io/api-resource-cleanup" {
		t.Errorf("finalizers = %v, want standby finalizer preserved", finalizers)
	}
}

func TestHubHAStandbySyncer_Sync_ReturnsAggregateErrors(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	cmOne := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cm-one", Namespace: "default"},
	}
	cmTwo := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cm-two", Namespace: "default"},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cmOne, cmTwo).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				switch obj.GetName() {
				case "cm-one":
					return fmt.Errorf("delete failure one")
				case "cm-two":
					return fmt.Errorf("delete failure two")
				default:
					return c.Delete(ctx, obj, opts...)
				}
			},
		}).
		Build()

	syncer := NewHubHAStandbySyncer(fakeClient)

	bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
	bundle.Delete = []generic.ObjectMetadata{
		{
			Name:      "cm-one",
			Namespace: "default",
			Group:     "",
			Version:   "v1",
			Kind:      "ConfigMap",
		},
		{
			Name:      "cm-two",
			Namespace: "default",
			Group:     "",
			Version:   "v1",
			Kind:      "ConfigMap",
		},
	}

	evt := cloudevents.NewEvent()
	evt.SetType(constants.HubHAResourcesMsgKey)
	evt.SetSource("hub1")
	if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
		t.Fatalf("SetData() error = %v", err)
	}

	err := syncer.Sync(context.Background(), &evt)
	assertSyncAggregateErrors(t, err, 2, "delete failure one", "delete failure two")
}

func hubHALabeledConfigMap(name, namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
				"labels": map[string]interface{}{
					"hive.openshift.io/secret-type": "kubeconfig",
				},
			},
			"data": map[string]interface{}{
				"key": "value",
			},
		},
	}
}

func hubHAReplicaConfigMap(name, source string) *unstructured.Unstructured {
	obj := hubHALabeledConfigMap(name, "default")
	obj.SetAnnotations(map[string]string{hubHAReplicaSourceAnnotation: source})
	return obj
}

func TestHubHAStandbySyncer_Sync_ResyncMetadata_CleansStaleResources(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	keep := hubHAReplicaConfigMap("keep-cm", "hub1")
	stale := hubHAReplicaConfigMap("stale-cm", "hub1")
	otherSource := hubHAReplicaConfigMap("other-source-cm", "hub2")
	unmarked := hubHALabeledConfigMap("eligible-but-unmarked-cm", "default")
	// Unlabeled ConfigMap should not be deleted by Hub HA cleanup.
	localOnly := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      "local-only-cm",
				"namespace": "default",
			},
			"data": map[string]interface{}{"key": "value"},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(keep, stale, localOnly, otherSource, unmarked).
		Build()
	syncer := NewHubHAStandbySyncer(cl)

	bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
	bundle.ResyncMetadata = []generic.ObjectMetadata{
		{Namespace: "default", Name: "keep-cm", Group: "", Version: "v1", Kind: "ConfigMap"},
	}

	evt := cloudevents.NewEvent()
	evt.SetType(constants.HubHAResourcesMsgKey)
	evt.SetSource("hub1")
	if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
		t.Fatalf("SetData() error = %v", err)
	}

	if err := syncer.Sync(context.Background(), &evt); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	ctx := context.Background()
	keepObj := &unstructured.Unstructured{}
	keepObj.SetAPIVersion("v1")
	keepObj.SetKind("ConfigMap")
	if err := cl.Get(ctx, types.NamespacedName{Name: "keep-cm", Namespace: "default"}, keepObj); err != nil {
		t.Fatalf("expected keep-cm to remain: %v", err)
	}

	staleObj := &unstructured.Unstructured{}
	staleObj.SetAPIVersion("v1")
	staleObj.SetKind("ConfigMap")
	err := cl.Get(ctx, types.NamespacedName{Name: "stale-cm", Namespace: "default"}, staleObj)
	if err == nil {
		t.Fatal("expected stale-cm to be deleted")
	}
	if !errors.IsNotFound(err) {
		t.Fatalf("expected NotFound for stale-cm, got: %v", err)
	}

	for _, obj := range []*unstructured.Unstructured{localOnly, otherSource, unmarked} {
		key := client.ObjectKeyFromObject(obj)
		if err := cl.Get(ctx, key, obj); err != nil {
			t.Errorf("expected %s to remain: %v", key, err)
		}
	}
}

func TestHubHAStandbySyncer_Sync_ResyncMetadata_WaitsForComplete(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	stale := hubHAReplicaConfigMap("stale-cm", "hub1")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stale).Build()
	syncer := NewHubHAStandbySyncer(cl)

	partial := generic.NewGenericBundle[*unstructured.Unstructured]()
	partial.ResyncMetadata = []generic.ObjectMetadata{
		{Group: "", Version: "v1", Kind: "ConfigMap", InventoryBegin: true},
		{Namespace: "default", Name: "keep-cm", Group: "", Version: "v1", Kind: "ConfigMap"},
	}
	partialEvt := cloudevents.NewEvent()
	partialEvt.SetType(constants.HubHAResourcesMsgKey)
	partialEvt.SetSource("hub1")
	if err := partialEvt.SetData(cloudevents.ApplicationJSON, partial); err != nil {
		t.Fatalf("SetData() error = %v", err)
	}
	if err := syncer.Sync(context.Background(), &partialEvt); err != nil {
		t.Fatalf("Sync() partial error = %v", err)
	}

	ctx := context.Background()
	staleObj := &unstructured.Unstructured{}
	staleObj.SetAPIVersion("v1")
	staleObj.SetKind("ConfigMap")
	if err := cl.Get(ctx, types.NamespacedName{Name: "stale-cm", Namespace: "default"}, staleObj); err != nil {
		t.Fatalf("stale-cm should still exist before Complete, got: %v", err)
	}

	final := generic.NewGenericBundle[*unstructured.Unstructured]()
	final.ResyncMetadata = []generic.ObjectMetadata{
		{Group: "", Version: "v1", Kind: "ConfigMap", Complete: true},
	}
	finalEvt := cloudevents.NewEvent()
	finalEvt.SetType(constants.HubHAResourcesMsgKey)
	finalEvt.SetSource("hub1")
	if err := finalEvt.SetData(cloudevents.ApplicationJSON, final); err != nil {
		t.Fatalf("SetData() error = %v", err)
	}
	if err := syncer.Sync(context.Background(), &finalEvt); err != nil {
		t.Fatalf("Sync() complete error = %v", err)
	}

	err := cl.Get(ctx, types.NamespacedName{Name: "stale-cm", Namespace: "default"}, staleObj)
	if err == nil {
		t.Fatal("expected stale-cm to be deleted after Complete")
	}
	if !errors.IsNotFound(err) {
		t.Fatalf("expected NotFound for stale-cm, got: %v", err)
	}
}

func TestHubHAStandbySyncer_Sync_ResyncMetadata_EmptyInventory_DeletesSourceReplicas(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	stale := hubHAReplicaConfigMap("stale-cm", "hub1")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stale).Build()
	syncer := NewHubHAStandbySyncer(cl)

	bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
	bundle.ResyncMetadata = []generic.ObjectMetadata{
		{Group: "", Version: "v1", Kind: "ConfigMap", InventoryBegin: true},
		{Group: "", Version: "v1", Kind: "ConfigMap", Complete: true},
	}
	evt := cloudevents.NewEvent()
	evt.SetType(constants.HubHAResourcesMsgKey)
	evt.SetSource("hub1")
	if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
		t.Fatalf("SetData() error = %v", err)
	}
	if err := syncer.Sync(context.Background(), &evt); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	staleObj := &unstructured.Unstructured{}
	staleObj.SetAPIVersion("v1")
	staleObj.SetKind("ConfigMap")
	err := cl.Get(context.Background(), types.NamespacedName{Name: "stale-cm", Namespace: "default"}, staleObj)
	if err == nil {
		t.Fatal("expected stale-cm to be deleted for empty inventory")
	}
	if !errors.IsNotFound(err) {
		t.Fatalf("expected NotFound for stale-cm, got: %v", err)
	}
}

func TestHubHAStandbySyncer_Sync_ResyncMetadata_BeginMiddleComplete(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	keep1 := hubHAReplicaConfigMap("keep-1", "hub1")
	keep2 := hubHAReplicaConfigMap("keep-2", "hub1")
	stale := hubHAReplicaConfigMap("stale-cm", "hub1")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(keep1, keep2, stale).Build()
	syncer := NewHubHAStandbySyncer(cl)

	syncMeta := func(source string, metas []generic.ObjectMetadata) {
		t.Helper()
		bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
		bundle.ResyncMetadata = metas
		evt := cloudevents.NewEvent()
		evt.SetType(constants.HubHAResourcesMsgKey)
		evt.SetSource(source)
		if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
			t.Fatalf("SetData() error = %v", err)
		}
		if err := syncer.Sync(context.Background(), &evt); err != nil {
			t.Fatalf("Sync() error = %v", err)
		}
	}

	// Begin frame with first live object.
	syncMeta("hub1", []generic.ObjectMetadata{
		{Group: "", Version: "v1", Kind: "ConfigMap", InventoryBegin: true},
		{Namespace: "default", Name: "keep-1", Group: "", Version: "v1", Kind: "ConfigMap"},
	})
	// A different source's inventory for the same GVK must not reset hub1's session.
	syncMeta("hub2", []generic.ObjectMetadata{
		{Group: "", Version: "v1", Kind: "ConfigMap", InventoryBegin: true},
		{Group: "", Version: "v1", Kind: "ConfigMap", Complete: true},
	})
	// Markerless middle frame must append, not run legacy cleanup (which would delete keep-1).
	syncMeta("hub1", []generic.ObjectMetadata{
		{Namespace: "default", Name: "keep-2", Group: "", Version: "v1", Kind: "ConfigMap"},
	})
	syncMeta("hub1", []generic.ObjectMetadata{
		{Group: "", Version: "v1", Kind: "ConfigMap", Complete: true},
	})

	ctx := context.Background()
	for _, name := range []string{"keep-1", "keep-2"} {
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion("v1")
		obj.SetKind("ConfigMap")
		if err := cl.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, obj); err != nil {
			t.Fatalf("expected %s to remain after Begin/middle/Complete: %v", name, err)
		}
	}
	staleObj := &unstructured.Unstructured{}
	staleObj.SetAPIVersion("v1")
	staleObj.SetKind("ConfigMap")
	err := cl.Get(ctx, types.NamespacedName{Name: "stale-cm", Namespace: "default"}, staleObj)
	if err == nil {
		t.Fatal("expected stale-cm to be deleted after Complete")
	}
	if !errors.IsNotFound(err) {
		t.Fatalf("expected NotFound for stale-cm, got: %v", err)
	}
}

func TestHubHAStandbySyncer_Sync_ResyncMetadata_RetryAfterCleanupFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	keep := hubHAReplicaConfigMap("keep-cm", "hub1")
	stale := hubHAReplicaConfigMap("stale-cm", "hub1")
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(keep, stale).Build()

	var deleteCalls atomicInt
	cl := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetName() == "stale-cm" {
				if deleteCalls.add(1) == 1 {
					return fmt.Errorf("transient delete failure")
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	syncer := NewHubHAStandbySyncer(cl)

	syncMeta := func(metas []generic.ObjectMetadata) error {
		bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
		bundle.ResyncMetadata = metas
		evt := cloudevents.NewEvent()
		evt.SetType(constants.HubHAResourcesMsgKey)
		evt.SetSource("hub1")
		if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
			return err
		}
		return syncer.Sync(context.Background(), &evt)
	}

	if err := syncMeta([]generic.ObjectMetadata{
		{Group: "", Version: "v1", Kind: "ConfigMap", InventoryBegin: true},
		{Namespace: "default", Name: "keep-cm", Group: "", Version: "v1", Kind: "ConfigMap"},
		{Group: "", Version: "v1", Kind: "ConfigMap", Complete: true},
	}); err == nil {
		t.Fatal("expected cleanup failure on first Complete")
	}

	ctx := context.Background()
	staleObj := &unstructured.Unstructured{}
	staleObj.SetAPIVersion("v1")
	staleObj.SetKind("ConfigMap")
	if err := cl.Get(ctx, types.NamespacedName{Name: "stale-cm", Namespace: "default"}, staleObj); err != nil {
		t.Fatalf("stale-cm should remain after failed cleanup: %v", err)
	}

	// Retry Complete only — session must still hold keep-cm so cleanup does not delete it.
	if err := syncMeta([]generic.ObjectMetadata{
		{Group: "", Version: "v1", Kind: "ConfigMap", Complete: true},
	}); err != nil {
		t.Fatalf("retry Complete error = %v", err)
	}

	keepObj := &unstructured.Unstructured{}
	keepObj.SetAPIVersion("v1")
	keepObj.SetKind("ConfigMap")
	if err := cl.Get(ctx, types.NamespacedName{Name: "keep-cm", Namespace: "default"}, keepObj); err != nil {
		t.Fatalf("expected keep-cm to remain after retry: %v", err)
	}
	err := cl.Get(ctx, types.NamespacedName{Name: "stale-cm", Namespace: "default"}, staleObj)
	if err == nil {
		t.Fatal("expected stale-cm to be deleted after successful retry")
	}
	if !errors.IsNotFound(err) {
		t.Fatalf("expected NotFound for stale-cm, got: %v", err)
	}
}

func TestHubHAStandbySyncer_StaleCleanupRechecksChangedReplica(t *testing.T) {
	ctx := context.Background()
	stale := hubHAReplicaConfigMap("stale-cm", "hub1")
	base := fake.NewClientBuilder().WithObjects(stale).Build()
	changed := false
	cl := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if !changed {
				changed = true
				current := stale.DeepCopy()
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
					return err
				}
				current.SetAnnotations(nil)
				if err := c.Update(ctx, current); err != nil {
					return err
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	syncer := NewHubHAStandbySyncer(cl)
	inventory := []generic.ObjectMetadata{{Version: "v1", Kind: "ConfigMap"}}
	if err := syncer.cleanupStaleResources(ctx, inventory, "hub1"); err == nil {
		t.Fatal("expected delete precondition to reject the changed resource")
	}
	if err := syncer.cleanupStaleResources(ctx, inventory, "hub1"); err != nil {
		t.Fatalf("cleanup retry failed: %v", err)
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(stale), stale); err != nil {
		t.Fatalf("expected the now-unmarked object to remain: %v", err)
	}
}

func TestHubHAStandbySyncer_Sync_ResyncMetadata_CompleteWithoutBegin_Ignored(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	stale := hubHAReplicaConfigMap("stale-cm", "hub1")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stale).Build()
	syncer := NewHubHAStandbySyncer(cl)

	bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
	bundle.ResyncMetadata = []generic.ObjectMetadata{
		{Group: "", Version: "v1", Kind: "ConfigMap", Complete: true},
	}
	evt := cloudevents.NewEvent()
	evt.SetType(constants.HubHAResourcesMsgKey)
	evt.SetSource("hub1")
	if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
		t.Fatalf("SetData() error = %v", err)
	}
	if err := syncer.Sync(context.Background(), &evt); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	staleObj := &unstructured.Unstructured{}
	staleObj.SetAPIVersion("v1")
	staleObj.SetKind("ConfigMap")
	err := cl.Get(context.Background(), types.NamespacedName{
		Name: "stale-cm", Namespace: "default",
	}, staleObj)
	if err != nil {
		t.Fatalf("Complete without Begin must not empty-delete inventory, got: %v", err)
	}
}

// TestHubHAStandbySyncer_Sync_ResyncMetadata_PreservesGlobalHubTopologyManagedClusters
// ensures ResyncMetadata stale cleanup on the global-hub standby does not delete
// imported hubs / local-cluster ManagedClusters that are not part of the active
// regional hub's spoke inventory (regression for Hub HA e2e BeforeAll).
func TestHubHAStandbySyncer_Sync_ResyncMetadata_PreservesGlobalHubTopologyManagedClusters(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	keepSpoke := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": managedClusterAPIVersion,
			"kind":       "ManagedCluster",
			"metadata": map[string]interface{}{
				"name": "spoke-keep",
			},
		},
	}
	staleSpoke := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": managedClusterAPIVersion,
			"kind":       "ManagedCluster",
			"metadata": map[string]interface{}{
				"name": "spoke-stale",
			},
		},
	}
	importedHub := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": managedClusterAPIVersion,
			"kind":       "ManagedCluster",
			"metadata": map[string]interface{}{
				"name": "hub1",
				"labels": map[string]interface{}{
					constants.GHDeployModeLabelKey: "default",
					constants.GHHubRoleLabelKey:    constants.GHHubRoleActive,
				},
			},
		},
	}
	otherHub := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": managedClusterAPIVersion,
			"kind":       "ManagedCluster",
			"metadata": map[string]interface{}{
				"name": "hub2",
				"labels": map[string]interface{}{
					constants.GHDeployModeLabelKey: "default",
				},
			},
		},
	}
	localCluster := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": managedClusterAPIVersion,
			"kind":       "ManagedCluster",
			"metadata": map[string]interface{}{
				"name": constants.LocalClusterName,
				"labels": map[string]interface{}{
					constants.LocalClusterName: "true",
				},
			},
		},
	}

	for _, obj := range []*unstructured.Unstructured{keepSpoke, staleSpoke, importedHub, otherHub, localCluster} {
		obj.SetAnnotations(map[string]string{hubHAReplicaSourceAnnotation: "hub1"})
	}
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(keepSpoke, staleSpoke, importedHub, otherHub, localCluster).
		Build()
	syncer := NewHubHAStandbySyncer(cl)

	bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
	bundle.ResyncMetadata = []generic.ObjectMetadata{
		{
			Group: "cluster.open-cluster-management.io", Version: "v1",
			Kind: "ManagedCluster", InventoryBegin: true,
		},
		{
			Name: "spoke-keep", Group: "cluster.open-cluster-management.io",
			Version: "v1", Kind: "ManagedCluster",
		},
		{
			Group: "cluster.open-cluster-management.io", Version: "v1",
			Kind: "ManagedCluster", Complete: true,
		},
	}
	evt := cloudevents.NewEvent()
	evt.SetType(constants.HubHAResourcesMsgKey)
	evt.SetSource("hub1")
	if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
		t.Fatalf("SetData() error = %v", err)
	}
	if err := syncer.Sync(context.Background(), &evt); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	ctx := context.Background()
	for _, name := range []string{"spoke-keep", "hub1", "hub2", constants.LocalClusterName} {
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion(managedClusterAPIVersion)
		obj.SetKind("ManagedCluster")
		if err := cl.Get(ctx, types.NamespacedName{Name: name}, obj); err != nil {
			t.Fatalf("expected ManagedCluster %s to remain: %v", name, err)
		}
	}

	staleObj := &unstructured.Unstructured{}
	staleObj.SetAPIVersion(managedClusterAPIVersion)
	staleObj.SetKind("ManagedCluster")
	err := cl.Get(ctx, types.NamespacedName{Name: "spoke-stale"}, staleObj)
	if err == nil {
		t.Fatal("expected spoke-stale ManagedCluster to be deleted")
	}
	if !errors.IsNotFound(err) {
		t.Fatalf("expected NotFound for spoke-stale, got: %v", err)
	}
}

func TestHubHAStandbySyncer_Sync_ResyncMetadata_PreservesLocalClusterManagementAddOn(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: groupAddonOCM, Version: "v1beta1", Kind: "ClusterManagementAddOn"}
	localAddon := &unstructured.Unstructured{}
	localAddon.SetGroupVersionKind(gvk)
	localAddon.SetName(constants.GHManagedClusterAddonName)
	localAddon.SetLabels(map[string]string{constants.GlobalHubOwnerLabelKey: constants.GHOperatorOwnerLabelVal})
	cl := fake.NewClientBuilder().WithObjects(localAddon).Build()
	syncer := NewHubHAStandbySyncer(cl)

	bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
	bundle.ResyncMetadata = []generic.ObjectMetadata{
		{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind, InventoryBegin: true},
		{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind, Complete: true},
	}
	evt := cloudevents.NewEvent()
	evt.SetType(constants.HubHAResourcesMsgKey)
	evt.SetSource("hub1")
	if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
		t.Fatalf("SetData() error = %v", err)
	}
	ctx := context.Background()
	if err := syncer.Sync(ctx, &evt); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(localAddon), localAddon); err != nil {
		t.Fatalf("expected local Global Hub controller add-on to remain: %v", err)
	}
}

func TestHubHAStandbySyncer_Sync_ResyncMetadata_PreservesHostedClusterSetBinding(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: groupClusterOCM, Version: "v1beta2", Kind: "ManagedClusterSetBinding"}
	newBinding := func(namespace, name string, operatorOwned bool) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		obj.SetNamespace(namespace)
		obj.SetName(name)
		if operatorOwned {
			obj.SetLabels(map[string]string{constants.GlobalHubOwnerLabelKey: constants.GHOperatorOwnerLabelVal})
		}
		return obj
	}

	// Use a non-default installation namespace: the operator renders the binding in the MGH namespace.
	hostedBinding := newBinding("custom-global-hub", "global", true)
	staleGlobal := newBinding("regional", "global", false)
	staleBinding := newBinding("custom-global-hub", "stale", true)
	for _, obj := range []*unstructured.Unstructured{hostedBinding, staleGlobal, staleBinding} {
		obj.SetAnnotations(map[string]string{hubHAReplicaSourceAnnotation: "hub1"})
	}
	cl := fake.NewClientBuilder().WithObjects(hostedBinding, staleGlobal, staleBinding).Build()
	syncer := NewHubHAStandbySyncer(cl)

	bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
	bundle.ResyncMetadata = []generic.ObjectMetadata{
		{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind, InventoryBegin: true},
		{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind, Complete: true},
	}
	evt := cloudevents.NewEvent()
	evt.SetType(constants.HubHAResourcesMsgKey)
	evt.SetSource("hub1")
	if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
		t.Fatalf("SetData() error = %v", err)
	}
	ctx := context.Background()
	if err := syncer.Sync(ctx, &evt); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	if err := cl.Get(ctx, client.ObjectKeyFromObject(hostedBinding), hostedBinding); err != nil {
		t.Errorf("expected operator-owned global binding to remain: %v", err)
	}
	for _, obj := range []*unstructured.Unstructured{staleGlobal, staleBinding} {
		key := client.ObjectKeyFromObject(obj)
		if err := cl.Get(ctx, key, obj); !errors.IsNotFound(err) {
			t.Errorf("expected stale binding %s to be deleted, got: %v", key, err)
		}
	}
}

func TestHubHAStandbySyncer_SkipsLocalClusterManagedClusterApply(t *testing.T) {
	scheme := newTestScheme()
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	syncer := NewHubHAStandbySyncer(cl)

	localCluster := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": managedClusterAPIVersion,
			"kind":       "ManagedCluster",
			"metadata": map[string]interface{}{
				"name": "regionalhub-local-cluster",
				"labels": map[string]interface{}{
					constants.LocalClusterName: "true",
				},
			},
		},
	}

	bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
	bundle.Update = []*unstructured.Unstructured{localCluster}

	evt := cloudevents.NewEvent()
	evt.SetType(constants.HubHAResourcesMsgKey)
	evt.SetSource("hub1")
	if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
		t.Fatalf("SetData() error = %v", err)
	}
	if err := syncer.Sync(context.Background(), &evt); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(managedClusterAPIVersion)
	obj.SetKind("ManagedCluster")
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "regionalhub-local-cluster"}, obj); err == nil {
		t.Fatal("local cluster ManagedCluster should not be created on standby hub")
	} else if !errors.IsNotFound(err) {
		t.Fatalf("expected NotFound, got: %v", err)
	}
}

func TestShouldSuppressMetricsResource(t *testing.T) {
	tests := []struct {
		name     string
		group    string
		version  string
		kind     string
		suppress bool
	}{
		{
			name:     "ObservabilityAddon is suppressed",
			group:    "observability.open-cluster-management.io",
			version:  "v1beta1",
			kind:     "ObservabilityAddon",
			suppress: true,
		},
		{
			name:     "MultiClusterObservability is suppressed",
			group:    "observability.open-cluster-management.io",
			version:  "v1beta2",
			kind:     "MultiClusterObservability",
			suppress: true,
		},
		{
			name:     "Observatorium is suppressed",
			group:    "core.observatorium.io",
			version:  "v1alpha1",
			kind:     "Observatorium",
			suppress: true,
		},
		{
			name:     "ConfigMap is not suppressed",
			group:    "",
			version:  "v1",
			kind:     "ConfigMap",
			suppress: false,
		},
		{
			name:     "ManagedCluster is not suppressed",
			group:    "cluster.open-cluster-management.io",
			version:  "v1",
			kind:     "ManagedCluster",
			suppress: false,
		},
		{
			name:     "Policy is not suppressed",
			group:    "policy.open-cluster-management.io",
			version:  "v1",
			kind:     "Policy",
			suppress: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gvk := schema.GroupVersionKind{Group: tt.group, Version: tt.version, Kind: tt.kind}
			if got := shouldSuppressMetricsResource(gvk); got != tt.suppress {
				t.Errorf("shouldSuppressMetricsResource(%v) = %v, want %v", gvk, got, tt.suppress)
			}
		})
	}
}

func TestFilterSuppressedObjects(t *testing.T) {
	cases := []struct {
		name       string
		apiVersion string
		kind       string
		objName    string
		namespace  string
		kept       bool
	}{
		{
			"ObservabilityAddon filtered", "observability.open-cluster-management.io/v1beta1",
			"ObservabilityAddon", "obs-addon", "spoke", false,
		},
		{"MCO filtered", "observability.open-cluster-management.io/v1beta2", "MultiClusterObservability", "mco", "", false},
		{"Observatorium filtered", "core.observatorium.io/v1alpha1", "Observatorium", "obs", "obs-ns", false},
		{"ConfigMap kept", "v1", "ConfigMap", "my-cm", "default", true},
		{"Policy kept", "policy.open-cluster-management.io/v1", "Policy", "my-policy", "default", true},
	}

	objects := make([]*unstructured.Unstructured, 0, len(cases))
	for _, tc := range cases {
		objects = append(objects, &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": tc.apiVersion,
				"kind":       tc.kind,
				"metadata":   map[string]interface{}{"name": tc.objName, "namespace": tc.namespace},
			},
		})
	}

	filtered := filterSuppressedObjects(objects, "hub1")
	keptNames := make(map[string]bool)
	for _, obj := range filtered {
		keptNames[obj.GetName()] = true
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if keptNames[tc.objName] != tc.kept {
				t.Errorf("object %s: kept=%v, want %v", tc.objName, keptNames[tc.objName], tc.kept)
			}
		})
	}
}

func TestFilterSuppressedMetadata(t *testing.T) {
	metadata := []generic.ObjectMetadata{
		{
			Group: "observability.open-cluster-management.io", Version: "v1beta1",
			Kind: "ObservabilityAddon", Name: "addon", Namespace: "spoke",
		},
		{Group: "", Version: "v1", Kind: "ConfigMap", Name: "cm", Namespace: "default"},
		{Group: "core.observatorium.io", Version: "v1alpha1", Kind: "Observatorium", Name: "obs", Namespace: "obs-ns"},
	}

	filtered := filterSuppressedMetadata(metadata, "hub1")
	if len(filtered) != 1 || filtered[0].Name != "cm" {
		t.Fatalf("expected only ConfigMap kept, got %d items", len(filtered))
	}
}

func TestHubHAStandbySyncer_Sync_SuppressesObservabilityInBundle(t *testing.T) {
	scheme := runtime.NewScheme()

	existingCM := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      "delete-me",
				"namespace": "default",
			},
			"data": map[string]interface{}{"key": "value"},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingCM).Build()
	syncer := NewHubHAStandbySyncer(cl)

	bundle := generic.NewGenericBundle[*unstructured.Unstructured]()
	bundle.Create = []*unstructured.Unstructured{
		{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": "allowed-cm", "namespace": "default"},
			"data":     map[string]interface{}{"key": "value"},
		}},
		{Object: map[string]interface{}{
			"apiVersion": "observability.open-cluster-management.io/v1beta1", "kind": "ObservabilityAddon",
			"metadata": map[string]interface{}{"name": "obs-addon", "namespace": "spoke-cluster"},
		}},
	}
	bundle.Update = []*unstructured.Unstructured{
		{Object: map[string]interface{}{
			"apiVersion": "observability.open-cluster-management.io/v1beta2", "kind": "MultiClusterObservability",
			"metadata": map[string]interface{}{"name": "observability"},
		}},
	}
	bundle.Delete = []generic.ObjectMetadata{
		{Name: "delete-me", Namespace: "default", Group: "", Version: "v1", Kind: "ConfigMap"},
		{
			Name: "obs-addon", Namespace: "spoke-cluster",
			Group: "observability.open-cluster-management.io", Version: "v1beta1", Kind: "ObservabilityAddon",
		},
	}

	evt := cloudevents.NewEvent()
	evt.SetType(constants.HubHAResourcesMsgKey)
	evt.SetSource("hub1")
	if err := evt.SetData(cloudevents.ApplicationJSON, bundle); err != nil {
		t.Fatalf("SetData() error = %v", err)
	}

	if err := syncer.Sync(context.Background(), &evt); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	ctx := context.Background()

	cm := &unstructured.Unstructured{}
	cm.SetAPIVersion("v1")
	cm.SetKind("ConfigMap")
	if err := cl.Get(ctx, types.NamespacedName{Name: "allowed-cm", Namespace: "default"}, cm); err != nil {
		t.Fatalf("expected allowed-cm to be created: %v", err)
	}

	addon := &unstructured.Unstructured{}
	addon.SetAPIVersion("observability.open-cluster-management.io/v1beta1")
	addon.SetKind("ObservabilityAddon")
	if err := cl.Get(ctx, types.NamespacedName{Name: "obs-addon", Namespace: "spoke-cluster"}, addon); err == nil {
		t.Fatal("ObservabilityAddon should not be created on standby hub")
	}

	mco := &unstructured.Unstructured{}
	mco.SetAPIVersion("observability.open-cluster-management.io/v1beta2")
	mco.SetKind("MultiClusterObservability")
	if err := cl.Get(ctx, types.NamespacedName{Name: "observability"}, mco); err == nil {
		t.Fatal("MultiClusterObservability should not be created on standby hub")
	}

	deletedCM := &unstructured.Unstructured{}
	deletedCM.SetAPIVersion("v1")
	deletedCM.SetKind("ConfigMap")
	err := cl.Get(ctx, types.NamespacedName{Name: "delete-me", Namespace: "default"}, deletedCM)
	if err == nil {
		t.Fatal("expected delete-me ConfigMap to be deleted")
	}
	if !errors.IsNotFound(err) {
		t.Fatalf("expected NotFound for delete-me, got: %v", err)
	}
}

func TestHubHAStandbySyncer_CleanupPreExisting_ListFailureContinues(t *testing.T) {
	scheme := runtime.NewScheme()

	preExistingAddon := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "observability.open-cluster-management.io/v1beta1",
			"kind":       "ObservabilityAddon",
			"metadata": map[string]interface{}{
				"name":      "obs-addon",
				"namespace": "spoke-cluster",
			},
		},
	}

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(preExistingAddon).
		Build()

	cl := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			gvk := list.GetObjectKind().GroupVersionKind()
			if gvk.Kind == "MultiClusterObservabilityList" {
				return fmt.Errorf("simulated list failure for MCO")
			}
			return c.List(ctx, list, opts...)
		},
	})
	syncer := NewHubHAStandbySyncer(cl)

	ctx := context.Background()
	err := syncer.cleanupPreExistingSuppressedResources(ctx)
	if err == nil {
		t.Fatal("expected error from list failure")
	}
	if !strings.Contains(err.Error(), "simulated list failure for MCO") {
		t.Fatalf("expected list failure in error, got: %v", err)
	}

	// ObservabilityAddon should still be cleaned up despite MCO list failure
	addonResult := &unstructured.Unstructured{}
	addonResult.SetGroupVersionKind(preExistingAddon.GroupVersionKind())
	getErr := cl.Get(ctx, types.NamespacedName{Name: "obs-addon", Namespace: "spoke-cluster"}, addonResult)
	if getErr == nil {
		t.Fatal("ObservabilityAddon should have been deleted even though MCO list failed")
	}
	if !errors.IsNotFound(getErr) {
		t.Fatalf("expected NotFound for ObservabilityAddon, got: %v", getErr)
	}
}

func TestHubHAStandbySyncer_CleanupPreExisting_DeleteFailureReported(t *testing.T) {
	scheme := runtime.NewScheme()

	preExistingAddon := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "observability.open-cluster-management.io/v1beta1",
			"kind":       "ObservabilityAddon",
			"metadata": map[string]interface{}{
				"name":      "obs-addon",
				"namespace": "spoke-cluster",
			},
		},
	}

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(preExistingAddon).
		Build()

	cl := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetName() == "obs-addon" {
				return fmt.Errorf("simulated delete failure")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	syncer := NewHubHAStandbySyncer(cl)

	ctx := context.Background()
	err := syncer.cleanupPreExistingSuppressedResources(ctx)
	if err == nil {
		t.Fatal("expected error from delete failure")
	}
	if !strings.Contains(err.Error(), "simulated delete failure") {
		t.Fatalf("expected delete failure in error, got: %v", err)
	}
}

func TestHubHAStandbySyncer_CleanupPreExisting_PartialFailure(t *testing.T) {
	scheme := runtime.NewScheme()

	preExistingAddon := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "observability.open-cluster-management.io/v1beta1",
			"kind":       "ObservabilityAddon",
			"metadata": map[string]interface{}{
				"name":      "obs-addon",
				"namespace": "spoke-cluster",
			},
		},
	}
	preExistingMCO := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "observability.open-cluster-management.io/v1beta2",
			"kind":       "MultiClusterObservability",
			"metadata": map[string]interface{}{
				"name": "observability",
			},
		},
	}

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(preExistingAddon, preExistingMCO).
		Build()

	cl := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetName() == "obs-addon" {
				return fmt.Errorf("addon delete failure")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	syncer := NewHubHAStandbySyncer(cl)

	ctx := context.Background()
	err := syncer.cleanupPreExistingSuppressedResources(ctx)
	if err == nil {
		t.Fatal("expected error from partial failure")
	}
	if !strings.Contains(err.Error(), "addon delete failure") {
		t.Fatalf("expected addon delete failure in error, got: %v", err)
	}

	// MCO should be successfully deleted despite addon failure
	mcoResult := &unstructured.Unstructured{}
	mcoResult.SetGroupVersionKind(preExistingMCO.GroupVersionKind())
	getErr := cl.Get(ctx, types.NamespacedName{Name: "observability"}, mcoResult)
	if getErr == nil {
		t.Fatal("MCO should have been deleted even though addon delete failed")
	}
	if !errors.IsNotFound(getErr) {
		t.Fatalf("expected NotFound for MCO, got: %v", getErr)
	}
}

func TestHubHAStandbySyncer_CleanupPreExistingSuppressedResources(t *testing.T) {
	scheme := runtime.NewScheme()

	preExistingAddon := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "observability.open-cluster-management.io/v1beta1",
			"kind":       "ObservabilityAddon",
			"metadata": map[string]interface{}{
				"name":      "obs-addon",
				"namespace": "spoke-cluster",
			},
		},
	}
	preExistingMCO := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "observability.open-cluster-management.io/v1beta2",
			"kind":       "MultiClusterObservability",
			"metadata": map[string]interface{}{
				"name": "observability",
			},
		},
	}
	allowedCM := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      "allowed-cm",
				"namespace": "default",
			},
			"data": map[string]interface{}{"key": "value"},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(preExistingAddon, preExistingMCO, allowedCM).
		Build()
	syncer := NewHubHAStandbySyncer(cl)

	ctx := context.Background()
	if err := syncer.cleanupPreExistingSuppressedResources(ctx); err != nil {
		t.Fatalf("cleanupPreExistingSuppressedResources() error = %v", err)
	}

	addonResult := &unstructured.Unstructured{}
	addonResult.SetGroupVersionKind(preExistingAddon.GroupVersionKind())
	err := cl.Get(ctx, types.NamespacedName{Name: "obs-addon", Namespace: "spoke-cluster"}, addonResult)
	if err == nil {
		t.Fatal("pre-existing ObservabilityAddon should have been deleted")
	}
	if !errors.IsNotFound(err) {
		t.Fatalf("expected NotFound for ObservabilityAddon, got: %v", err)
	}

	mcoResult := &unstructured.Unstructured{}
	mcoResult.SetGroupVersionKind(preExistingMCO.GroupVersionKind())
	err = cl.Get(ctx, types.NamespacedName{Name: "observability"}, mcoResult)
	if err == nil {
		t.Fatal("pre-existing MultiClusterObservability should have been deleted")
	}
	if !errors.IsNotFound(err) {
		t.Fatalf("expected NotFound for MultiClusterObservability, got: %v", err)
	}

	cmResult := &unstructured.Unstructured{}
	cmResult.SetAPIVersion("v1")
	cmResult.SetKind("ConfigMap")
	if err := cl.Get(ctx, types.NamespacedName{Name: "allowed-cm", Namespace: "default"}, cmResult); err != nil {
		t.Fatalf("allowed ConfigMap should NOT have been deleted: %v", err)
	}
}

// atomicInt is a tiny counter for interceptor tests without importing sync/atomic in assertions.
type atomicInt struct{ v int }

func (a *atomicInt) add(n int) int {
	a.v += n
	return a.v
}
