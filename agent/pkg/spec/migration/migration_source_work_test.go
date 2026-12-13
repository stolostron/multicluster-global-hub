// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package migration

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	apiconstants "github.com/stolostron/cluster-lifecycle-api/constants"
	mchv1 "github.com/stolostron/multiclusterhub-operator/api/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	workv1 "open-cluster-management.io/api/work/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stolostron/multicluster-global-hub/agent/pkg/configs"
	"github.com/stolostron/multicluster-global-hub/pkg/bundle/migration"
)

func newTestKlusterletWork(cluster string, uid types.UID) *workv1.ManifestWork {
	klusterletRaw := []byte(`{"apiVersion":"operator.open-cluster-management.io/v1","kind":"Klusterlet","metadata":{"name":"klusterlet"},"spec":{"clusterName":"` + cluster + `"}}`)
	deployRaw := []byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"klusterlet","namespace":"open-cluster-management"}}`)
	// The spoke's own bootstrap credential; MultipleHubs needs it as the current-hub entry.
	sourceBootstrapRaw := []byte(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-hub-kubeconfig","namespace":"open-cluster-management-agent"},"type":"Opaque","data":{"kubeconfig":"c291cmNl"}}`)
	return &workv1.ManifestWork{
		ObjectMeta: metav1.ObjectMeta{
			Name:       cluster + "-klusterlet",
			Namespace:  cluster,
			UID:        uid,
			Generation: 1,
		},
		Spec: workv1.ManifestWorkSpec{
			Workload: workv1.ManifestsTemplate{
				Manifests: []workv1.Manifest{
					{RawExtension: runtime.RawExtension{Raw: klusterletRaw}},
					{RawExtension: runtime.RawExtension{Raw: deployRaw}},
					{RawExtension: runtime.RawExtension{Raw: sourceBootstrapRaw}},
				},
			},
			ManifestConfigs: []workv1.ManifestConfigOption{
				{
					ResourceIdentifier: workv1.ResourceIdentifier{Group: "operator.open-cluster-management.io", Resource: "klusterlets", Name: "klusterlet"},
					UpdateStrategy:     &workv1.UpdateStrategy{Type: workv1.UpdateStrategyTypeReadOnly},
				},
				{
					ResourceIdentifier: workv1.ResourceIdentifier{Group: "apps", Resource: "deployments", Namespace: "open-cluster-management", Name: "klusterlet"},
					UpdateStrategy:     &workv1.UpdateStrategy{Type: workv1.UpdateStrategyTypeReadOnly},
				},
			},
		},
	}
}

func newTestBootstrapSecret(toHub string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      bootstrapSecretNamePrefix + toHub,
			Namespace: "multicluster-engine",
		},
		Data: map[string][]byte{"kubeconfig": []byte("target-kubeconfig-data")},
	}
}

func newTestMCH(version string) *mchv1.MultiClusterHub {
	return &mchv1.MultiClusterHub{
		ObjectMeta: metav1.ObjectMeta{Name: "multiclusterhub", Namespace: "open-cluster-management"},
		Status:     mchv1.MultiClusterHubStatus{CurrentVersion: version},
	}
}

func newTestCluster(name string) *clusterv1.ManagedCluster {
	return &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       clusterv1.ManagedClusterSpec{HubAcceptsClient: true},
	}
}

// simulatedScopedControllerInterceptor mimics managedcluster-import-controller#1465:
//   - when allow-manifestwork-update="true" and migration-work-request matches work UID + payload SHA-256,
//     acknowledges migration-work-active and unlocks only the target Secret + Klusterlet (Deployment stays ReadOnly);
//   - when allow-manifestwork-update is removed while migration-work-request is retained,
//     clears migration-work-active, records migration-work-closed, and restores ReadOnly on every resource.
func simulatedScopedControllerInterceptor() interceptor.Funcs {
	return interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if mc, ok := obj.(*clusterv1.ManagedCluster); ok && !mc.Spec.HubAcceptsClient {
				prior := &clusterv1.ManagedCluster{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(mc), prior); err != nil {
					return err
				}
				if prior.Spec.HubAcceptsClient {
					work := &workv1.ManifestWork{}
					if err := c.Get(ctx, sourceWorkKey(mc.Name), work); err != nil {
						return err
					}
					closed := work.Annotations[migrationWindowClosed]
					if closed == "" || closed != work.Annotations[appliedRequestKey] || work.Annotations[migrationWindowActive] != "" || !sourceWorkAllReadOnly(work) {
						return fmt.Errorf("cutover before matching ReadOnly closure on %s", mc.Name)
					}
				}
			}
			if err := c.Update(ctx, obj, opts...); err != nil {
				return err
			}
			mc, ok := obj.(*clusterv1.ManagedCluster)
			if !ok {
				return nil
			}
			work := &workv1.ManifestWork{}
			if err := c.Get(ctx, sourceWorkKey(mc.Name), work); err != nil {
				return nil
			}
			optIn := mc.Annotations[migrationWindowOptIn]
			rawReq := mc.Annotations[migrationWindowRequest]
			if rawReq == "" && work.Annotations[migrationWindowActive] == "" {
				return nil
			}
			if optIn == "true" && rawReq != "" {
				var req migrationWorkRequest
				if err := json.Unmarshal([]byte(rawReq), &req); err != nil {
					return nil
				}
				payload, err := json.Marshal(work.Spec.Workload)
				if err != nil {
					return nil
				}
				if req.WorkUID != string(work.UID) || req.PayloadSHA256 != fmt.Sprintf("%x", sha256.Sum256(payload)) {
					return nil
				}
				updated := work.DeepCopy()
				if updated.Annotations == nil {
					updated.Annotations = map[string]string{}
				}
				updated.Annotations[migrationWindowActive] = rawReq
				delete(updated.Annotations, migrationWindowClosed)
				updated.Spec.ManifestConfigs = []workv1.ManifestConfigOption{
					{
						ResourceIdentifier: workv1.ResourceIdentifier{Group: "", Resource: "secrets", Namespace: "open-cluster-management-agent", Name: req.BootstrapSecret},
						UpdateStrategy:     nil,
					},
					{
						ResourceIdentifier: workv1.ResourceIdentifier{Group: "operator.open-cluster-management.io", Resource: "klusterlets", Name: "klusterlet"},
						UpdateStrategy:     nil,
					},
					{
						ResourceIdentifier: workv1.ResourceIdentifier{Group: "apps", Resource: "deployments", Namespace: "open-cluster-management", Name: "klusterlet"},
						UpdateStrategy:     &workv1.UpdateStrategy{Type: workv1.UpdateStrategyTypeReadOnly},
					},
				}
				return c.Update(ctx, updated)
			}
			if optIn != "true" && work.Annotations[migrationWindowActive] != "" {
				updated := work.DeepCopy()
				req := updated.Annotations[migrationWindowActive]
				delete(updated.Annotations, migrationWindowActive)
				updated.Annotations[migrationWindowClosed] = req
				for i := range updated.Spec.ManifestConfigs {
					updated.Spec.ManifestConfigs[i].UpdateStrategy = &workv1.UpdateStrategy{Type: workv1.UpdateStrategyTypeReadOnly}
				}
				return c.Update(ctx, updated)
			}
			return nil
		},
	}
}

func TestSourceWorkPollBudgetScalesWithBatchSize(t *testing.T) {
	now := time.Now()
	// Single cluster: reserve is 20s + 2s = 22s.
	ctxShort := withExpireTime(context.Background(), now.Add(20*time.Second))
	_, err := sourceWorkPollBudget(ctxShort, 1)
	require.Error(t, err, "must fail when remaining time does not exceed batch cutover reserve")

	ctxOne := withExpireTime(context.Background(), now.Add(2*time.Minute))
	budgetOne, err := sourceWorkPollBudget(ctxOne, 1)
	require.NoError(t, err)

	ctxLarge := withExpireTime(context.Background(), now.Add(2*time.Minute))
	budgetLarge, err := sourceWorkPollBudget(ctxLarge, 20)
	require.NoError(t, err)
	require.Less(t, budgetLarge, budgetOne, "larger batch must reserve more cutover time")

	// Reserve is capped at 90s even for huge batches.
	ctxHuge := withExpireTime(context.Background(), now.Add(2*time.Minute))
	budgetHuge, err := sourceWorkPollBudget(ctxHuge, 200)
	require.NoError(t, err)
	require.Greater(t, budgetHuge, 20*time.Second)
	require.LessOrEqual(t, budgetHuge, 31*time.Second)
}

func TestInitializingRejectsIncompatibleBatchBeforeWrites(t *testing.T) {
	scheme := configs.GetRuntimeScheme()
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(
			newTestMCH("5.0.0"),
			newTestCluster("spoke-good"),
			newTestCluster("spoke-missing-work"),
			newTestKlusterletWork("spoke-good", "uid-good"),
		).
		Build()

	syncer := &MigrationSourceSyncer{client: c, clusterErrors: map[string]string{}}
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "mig-1",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-good", "spoke-missing-work"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	err := syncer.initializing(withExpireTime(context.Background(), time.Now().Add(5*time.Minute)), evt)
	require.Error(t, err)

	// Zero writes: bootstrap secret must not exist and spoke-good must have no migration annotations.
	secret := &corev1.Secret{}
	err = c.Get(context.Background(), types.NamespacedName{Name: "bootstrap-hub2", Namespace: "multicluster-engine"}, secret)
	require.True(t, apierrors.IsNotFound(err), "bootstrap secret must not be created when preflight fails")

	mc := &clusterv1.ManagedCluster{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "spoke-good"}, mc))
	require.Empty(t, mc.Annotations, "spoke-good must remain untouched when another batch cluster fails preflight")
}

func TestInitializingPreparesPayloadThenRequestsScopedWindowAndRegisteringClosesBeforeCutover(t *testing.T) {
	scheme := configs.GetRuntimeScheme()
	work := newTestKlusterletWork("spoke-1", "uid-spoke-1")
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(newTestMCH("5.0.0"), newTestCluster("spoke-1"), work).
		WithInterceptorFuncs(simulatedScopedControllerInterceptor()).
		Build()

	syncer := &MigrationSourceSyncer{client: c, clusterErrors: map[string]string{}}
	ctx := withExpireTime(context.Background(), time.Now().Add(5*time.Minute))
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "mig-1",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}

	require.NoError(t, syncer.initializing(ctx, evt))

	// Verify cluster has exact opt-in="true" and a bound request.
	mc := &clusterv1.ManagedCluster{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "spoke-1"}, mc))
	require.Equal(t, "true", mc.Annotations[migrationWindowOptIn])
	require.NotEmpty(t, mc.Annotations[migrationWindowRequest])
	require.Contains(t, mc.Annotations, apiconstants.DisableAutoImportAnnotation)

	// Verify work has baseline saved, target payload written, and controller acknowledged active window
	// while Deployment stayed ReadOnly.
	updatedWork := &workv1.ManifestWork{}
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke-1"), updatedWork))
	require.Equal(t, mc.Annotations[migrationWindowRequest], updatedWork.Annotations[migrationWindowActive])
	require.NotEmpty(t, updatedWork.Annotations[migrationWorkBaselineAnnotation])

	// MultipleHubs failover requires the current-hub credential next to the target one,
	// with the target tried first and the current hub as fallback.
	objs, klIdx, err := decodeSourceWork(updatedWork)
	require.NoError(t, err)
	require.GreaterOrEqual(t, secretManifestIndex(objs, currentHubBootstrapKubeconfigName), 0,
		"current-hub bootstrap secret must be part of the migration payload")
	require.GreaterOrEqual(t, secretManifestIndex(objs, "bootstrap-hub2"), 0,
		"target bootstrap secret must be part of the migration payload")
	refs, _, err := unstructured.NestedSlice(objs[klIdx].Object,
		"spec", "registrationConfiguration", "bootstrapKubeConfigs", "localSecretsConfig", "kubeConfigSecrets")
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(refs), 2, "expected target and current-hub kubeconfig refs")
	first := refs[0].(map[string]interface{})["name"]
	last := refs[len(refs)-1].(map[string]interface{})["name"]
	require.Equal(t, "bootstrap-hub2", first, "target hub must be tried first")
	require.Equal(t, currentHubBootstrapKubeconfigName, last, "current hub must remain as fallback")

	// Simulate work-agent applying the migration payload at current generation.
	updatedWork.Generation = 2
	updatedWork.Status.Conditions = []metav1.Condition{{
		Type:               workv1.WorkApplied,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: 2,
		LastTransitionTime: metav1.Now(),
	}}
	require.NoError(t, c.Update(ctx, updatedWork))

	// Registering must verify Applied, record applied generation, close window (verifying ReadOnly),
	// remove request annotation, and set HubAcceptsClient=false.
	require.NoError(t, syncer.registering(ctx, evt))

	finalMC := &clusterv1.ManagedCluster{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "spoke-1"}, finalMC))
	require.False(t, finalMC.Spec.HubAcceptsClient)
	require.NotContains(t, finalMC.Annotations, migrationWindowOptIn)
	require.NotContains(t, finalMC.Annotations, migrationWindowRequest)

	finalWork := &workv1.ManifestWork{}
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke-1"), finalWork))
	require.Empty(t, finalWork.Annotations[migrationWindowActive])
	require.NotEmpty(t, finalWork.Annotations[migrationWindowClosed])
	require.True(t, sourceWorkAllReadOnly(finalWork))
}

func TestBootstrapReferencePrioritySurvivesRetry(t *testing.T) {
	kl := &unstructured.Unstructured{Object: map[string]interface{}{}}
	path := []string{"spec", "registrationConfiguration", "bootstrapKubeConfigs", "localSecretsConfig", "kubeConfigSecrets"}
	ref := func(name string) interface{} { return map[string]interface{}{"name": name} }
	initial := []interface{}{ref(currentHubBootstrapKubeconfigName), ref("other-1"), ref("target"), ref("other-2"), ref("target")}
	require.NoError(t, unstructured.SetNestedSlice(kl.Object, initial, path...), "seed pre-existing references")
	for i := 0; i < 2; i++ {
		require.NoError(t, applyMigrationRegistrationConfig(kl, "target"), "prepare registration on attempt %d", i+1)
		refs, _, err := unstructured.NestedSlice(kl.Object, path...)
		require.NoError(t, err, "read prepared references")
		require.Equal(t, []interface{}{ref("target"), ref("other-1"), ref("other-2"), ref(currentHubBootstrapKubeconfigName)}, refs, "preserve fallback order without duplicates")
	}
}

func TestInvalidSourceCredentialRejectsBatchBeforeFirstWrite(t *testing.T) {
	for _, bad := range []string{"missing", "invalid-base64"} {
		t.Run(bad, func(t *testing.T) {
			work := newTestKlusterletWork("two", "uid-two")
			if bad == "missing" {
				work.Spec.Workload.Manifests = work.Spec.Workload.Manifests[:2]
			} else {
				work.Spec.Workload.Manifests[2].Raw = []byte(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-hub-kubeconfig","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"%%%"}}`)
			}
			c := fake.NewClientBuilder().WithScheme(configs.GetRuntimeScheme()).WithObjects(newTestMCH("5.0.0"),
				newTestCluster("one"), newTestCluster("two"), newTestKlusterletWork("one", "uid-one"), work).Build()
			s := &MigrationSourceSyncer{client: c}
			secret := newTestBootstrapSecret("hub2")
			err := s.initializing(context.Background(), &migration.MigrationSourceBundle{MigrationId: "batch", ToHub: "hub2", ManagedClusters: []string{"one", "two"}, BootstrapSecret: secret})
			require.ErrorContains(t, err, "source work preflight failed", "reject the second work during preflight")
			err = c.Get(context.Background(), client.ObjectKeyFromObject(secret), &corev1.Secret{})
			require.True(t, apierrors.IsNotFound(err), "no shared Secret should have been created")
		})
	}
}

func TestBatchRequestsPublishedBeforeWaitingForAcknowledgement(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(configs.GetRuntimeScheme()).WithObjects(newTestMCH("5.0.0"),
		newTestCluster("one"), newTestCluster("two"), newTestKlusterletWork("one", "uid-one"), newTestKlusterletWork("two", "uid-two")).Build()
	s := &MigrationSourceSyncer{client: c}
	evt := &migration.MigrationSourceBundle{MigrationId: "batch", ToHub: "hub2", ManagedClusters: []string{"one", "two"}, BootstrapSecret: newTestBootstrapSecret("hub2")}
	// Neither request is acknowledged. An event expiry (not a parent context
	// deadline) must interrupt the wait, with both requests already published.
	err := s.initializing(withExpireTime(ctx, time.Now().Add(1500*time.Millisecond)), evt)
	require.ErrorContains(t, err, "acknowledge", "missing acknowledgements must fail the batch")
	for _, cluster := range evt.ManagedClusters {
		mc := &clusterv1.ManagedCluster{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Name: cluster}, mc), "read cluster %s", cluster)
		require.NotEmpty(t, mc.Annotations[migrationWindowRequest], "request for %s must already exist", cluster)
		require.True(t, mc.Spec.HubAcceptsClient, "unacknowledged cluster %s must not cut over", cluster)
	}
}

func TestInitializingFailsWhenControllerDoesNotAcknowledgeWindow(t *testing.T) {
	scheme := configs.GetRuntimeScheme()
	// No controller interceptor: simulates an ACM 5.0 hub whose import controller does not support #1465.
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(newTestMCH("5.0.0"), newTestCluster("spoke-1"), newTestKlusterletWork("spoke-1", "uid-1")).
		Build()

	syncer := &MigrationSourceSyncer{client: c, clusterErrors: map[string]string{}}
	// Tight context so the capability-ack poll fails quickly in unit tests.
	ctx, cancel := context.WithTimeout(withExpireTime(context.Background(), time.Now().Add(5*time.Minute)), 1200*time.Millisecond)
	defer cancel()
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "mig-unacked",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	err := syncer.initializing(ctx, evt)
	require.Error(t, err)
	require.Contains(t, err.Error(), "acknowledge")
}

func TestRegisteringRetriesIdempotentlyAfterWindowClosed(t *testing.T) {
	scheme := configs.GetRuntimeScheme()
	work := newTestKlusterletWork("spoke-1", "uid-spoke-1")
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(newTestMCH("5.0.0"), newTestCluster("spoke-1"), work).
		WithInterceptorFuncs(simulatedScopedControllerInterceptor()).
		Build()

	syncer := &MigrationSourceSyncer{client: c, clusterErrors: map[string]string{}}
	ctx := withExpireTime(context.Background(), time.Now().Add(5*time.Minute))
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "mig-retry",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	require.NoError(t, syncer.initializing(ctx, evt))

	updatedWork := &workv1.ManifestWork{}
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke-1"), updatedWork))
	updatedWork.Generation = 2
	updatedWork.Status.Conditions = []metav1.Condition{{
		Type:               workv1.WorkApplied,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: 2,
		LastTransitionTime: metav1.Now(),
	}}
	require.NoError(t, c.Update(ctx, updatedWork))

	// First registering succeeds and closes window.
	require.NoError(t, syncer.registering(ctx, evt))

	// Simulate a crash/retry where migration-work-request was left on ManagedCluster
	// after the work was already closed and ReadOnly.
	mc := &clusterv1.ManagedCluster{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "spoke-1"}, mc))
	if mc.Annotations == nil {
		mc.Annotations = map[string]string{}
	}
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke-1"), updatedWork), "read closure acknowledgement")
	mc.Annotations[migrationWindowRequest] = updatedWork.Annotations[migrationWindowClosed]
	require.NoError(t, c.Update(ctx, mc))

	// Second registering (e.g. after agent restart) must succeed idempotently AND clean up
	// the lingering migration-work-request annotation.
	require.NoError(t, syncer.registering(ctx, evt))
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "spoke-1"}, mc))
	require.NotContains(t, mc.Annotations, migrationWindowRequest)
	require.NotContains(t, mc.Annotations, migrationWindowOptIn)
	// Historical Applied=True does not attest a different ReadOnly workload.
	updatedWork.Spec.Workload.Manifests = updatedWork.Spec.Workload.Manifests[1:]
	require.NoError(t, c.Update(ctx, updatedWork), "simulate payload drift")
	_, _, err := syncer.checkMigrationSourceWorkApplied(ctx, c, "spoke-1", evt, evt.BootstrapSecret)
	require.Error(t, err, "reject closed retry after payload drift")
}

func TestRollbackRestoresOriginalSourceWorkAndCleansWindowAnnotations(t *testing.T) {
	scheme := configs.GetRuntimeScheme()
	work := newTestKlusterletWork("spoke-1", "uid-spoke-1")
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(newTestMCH("5.0.0"), newTestCluster("spoke-1"), work).
		WithInterceptorFuncs(simulatedScopedControllerInterceptor()).
		Build()

	syncer := &MigrationSourceSyncer{client: c, clusterErrors: map[string]string{}}
	ctx := withExpireTime(context.Background(), time.Now().Add(5*time.Minute))
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "mig-rb",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	require.NoError(t, syncer.initializing(ctx, evt))
	require.NoError(t, syncer.rollbackInitializing(ctx, evt))

	mc := &clusterv1.ManagedCluster{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "spoke-1"}, mc))
	require.NotContains(t, mc.Annotations, migrationWindowOptIn)
	require.NotContains(t, mc.Annotations, migrationWindowRequest)
	require.NotContains(t, mc.Annotations, apiconstants.DisableAutoImportAnnotation)

	restored := &workv1.ManifestWork{}
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke-1"), restored))
	require.Empty(t, restored.Annotations[migrationWindowActive], "rollback must close active migration window cleanly before restoring baseline")
	require.NotEmpty(t, restored.Annotations[migrationWindowClosed], "rollback must record window closure")
	require.True(t, sourceWorkAllReadOnly(restored), "rollback must confirm ReadOnly before restoring baseline")
	require.NotContains(t, restored.Annotations, migrationWorkBaselineAnnotation)
	require.NotContains(t, restored.Annotations, migrationWorkAppliedAnnotation)
	// Bootstrap secret manifest added during initializing must be removed on rollback.
	for _, m := range restored.Spec.Workload.Manifests {
		obj := &unstructured.Unstructured{}
		require.NoError(t, json.Unmarshal(m.Raw, &obj.Object))
		require.NotEqual(t, "bootstrap-hub2", obj.GetName())
	}
}

func TestForeignActiveWindowIsNotClosedByRollback(t *testing.T) {
	ctx := context.Background()
	w := newTestKlusterletWork("spoke", "uid")
	foreign := `{"migrationID":"other"}`
	w.Annotations = map[string]string{migrationWindowActive: foreign, migrationWorkBaselineAnnotation: foreign}
	mc := newTestCluster("spoke")
	mc.Annotations = map[string]string{migrationWindowRequest: foreign, migrationWindowOptIn: "true"}
	c := fake.NewClientBuilder().WithScheme(configs.GetRuntimeScheme()).WithObjects(mc, w).Build()
	s := &MigrationSourceSyncer{client: c}
	err := s.restoreMigrationSourceWork(ctx, "spoke", &migration.MigrationSourceBundle{MigrationId: "ours"})
	require.ErrorContains(t, err, "ownership", "reject foreign rollback before closing the window")
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "spoke"}, mc), "read foreign cluster")
	require.Equal(t, "true", mc.Annotations[migrationWindowOptIn], "leave foreign opt-in intact")
}

func TestExistingTargetSurvivesRollback(t *testing.T) {
	ctx := context.Background()
	w := newTestKlusterletWork("spoke", "uid")
	raw := []byte(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-hub2","namespace":"open-cluster-management-agent","labels":{"keep":"true"}},"data":{"other":"YWJj"}}`)
	w.Spec.Workload.Manifests = append(w.Spec.Workload.Manifests, workv1.Manifest{RawExtension: runtime.RawExtension{Raw: raw}})
	c := fake.NewClientBuilder().WithScheme(configs.GetRuntimeScheme()).WithObjects(w).Build()
	s := &MigrationSourceSyncer{client: c}
	evt := &migration.MigrationSourceBundle{MigrationId: "id"}
	_, _, err := s.prepareMigrationSourceWork(ctx, "spoke", evt, newTestBootstrapSecret("hub2"))
	require.NoError(t, err, "prepare existing target")
	require.NoError(t, s.restoreMigrationSourceWork(ctx, "spoke", evt), "restore existing target")
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke"), w), "read restored target")
	require.JSONEq(t, string(raw), string(w.Spec.Workload.Manifests[3].Raw), "keep labels, other data and missing original kubeconfig")
}

func TestCurrentHubBootstrapRemovedOnRollback(t *testing.T) {
	scheme := configs.GetRuntimeScheme()
	work := newTestKlusterletWork("spoke-1", "uid-rollback")
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(newTestMCH("5.0.0"), newTestCluster("spoke-1"), work).
		WithInterceptorFuncs(simulatedScopedControllerInterceptor()).
		Build()

	syncer := &MigrationSourceSyncer{client: c, clusterErrors: map[string]string{}}
	ctx := withExpireTime(context.Background(), time.Now().Add(5*time.Minute))
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "mig-rollback",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	require.NoError(t, syncer.initializing(ctx, evt))

	prepared := &workv1.ManifestWork{}
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke-1"), prepared))
	objs, _, err := decodeSourceWork(prepared)
	require.NoError(t, err)
	require.GreaterOrEqual(t, secretManifestIndex(objs, currentHubBootstrapKubeconfigName), 0)

	require.NoError(t, syncer.restoreMigrationSourceWork(ctx, "spoke-1", evt))

	restored := &workv1.ManifestWork{}
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke-1"), restored))
	restoredObjs, _, err := decodeSourceWork(restored)
	require.NoError(t, err)
	require.Equal(t, -1, secretManifestIndex(restoredObjs, currentHubBootstrapKubeconfigName),
		"rollback must remove the current-hub secret this migration added")
	require.Equal(t, -1, secretManifestIndex(restoredObjs, "bootstrap-hub2"),
		"rollback must remove the target bootstrap secret")
}

func TestRegistrationUsesRecordedMode(t *testing.T) {
	for _, tc := range []struct {
		mode, version string
		cutover       bool
	}{
		{"legacy:id", "2.17.0", true}, {"scoped:id", "", false}, {"legacy:different", "2.16.0", false}, {"", "2.16.0", false},
	} {
		t.Run(tc.mode+"/"+tc.version, func(t *testing.T) {
			mc := newTestCluster("spoke")
			mc.Annotations = map[string]string{sourceMigrationMode: tc.mode}
			c := fake.NewClientBuilder().WithScheme(configs.GetRuntimeScheme()).WithObjects(mc, newTestMCH(tc.version)).Build()
			s := &MigrationSourceSyncer{client: c}
			ctx := withExpireTime(context.Background(), time.Now().Add(time.Second))
			err := s.registering(ctx, &migration.MigrationSourceBundle{MigrationId: "id", ManagedClusters: []string{"spoke"}})
			if tc.cutover {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "spoke"}, mc))
			require.Equal(t, !tc.cutover, mc.Spec.HubAcceptsClient, "only recorded legacy mode may bypass the window gates")
		})
	}
}

func TestRollbackContinuesAfterRestoreFailure(t *testing.T) {
	bad, good := newTestCluster("bad"), newTestCluster("good")
	for _, mc := range []*clusterv1.ManagedCluster{bad, good} {
		mc.Annotations = map[string]string{apiconstants.DisableAutoImportAnnotation: "", sourceMigrationMode: "scoped:id"}
	}
	work := newTestKlusterletWork("bad", "uid-bad")
	work.Annotations = map[string]string{migrationWorkBaselineAnnotation: "malformed"}
	c := fake.NewClientBuilder().WithScheme(configs.GetRuntimeScheme()).WithObjects(bad, good, work).Build()
	s := &MigrationSourceSyncer{client: c}
	ctx := context.Background()
	err := s.rollbackInitializing(ctx, &migration.MigrationSourceBundle{MigrationId: "id", ManagedClusters: []string{"bad", "good"}, ToHub: "hub2"})
	require.ErrorContains(t, err, "decode migration baseline for cluster bad")
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "bad"}, bad))
	require.Contains(t, bad.Annotations, apiconstants.DisableAutoImportAnnotation, "failed cluster must remain paused")
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "good"}, good))
	require.NotContains(t, good.Annotations, apiconstants.DisableAutoImportAnnotation, "healthy cluster must finish cleanup")
}

func TestLegacyACM214Through216SkipsSourceWorkMutation(t *testing.T) {
	for _, v := range []string{"2.14.0", "2.15.2", "2.16.1"} {
		require.False(t, sourceWorkMutationSupported(v), "ACM %s must stay on legacy KlusterletConfig path", v)
	}
	for _, v := range []string{"2.17.0", "5.0.0", "5.1.0"} {
		require.True(t, sourceWorkMutationSupported(v), "ACM %s must use scoped migration window protocol", v)
	}
	require.True(t, isACM213("2.13.4"))
	require.False(t, isACM213("2.14.0"))
}
