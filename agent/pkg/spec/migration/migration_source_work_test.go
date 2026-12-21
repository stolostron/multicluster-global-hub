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
	klusterletRaw := []byte(
		`{"apiVersion":"operator.open-cluster-management.io/v1","kind":"Klusterlet","metadata":{"name":"klusterlet"},` +
			`"spec":{"clusterName":"` + cluster + `"}}`,
	)
	deployRaw := []byte(
		`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"klusterlet","namespace":"open-cluster-management"}}`,
	)
	// The spoke's own bootstrap credential; MultipleHubs needs it as the current-hub entry.
	sourceBootstrapRaw := []byte(
		`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-hub-kubeconfig",` +
			`"namespace":"open-cluster-management-agent"},"type":"Opaque","data":{"kubeconfig":"c291cmNl"}}`,
	)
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
					ResourceIdentifier: workv1.ResourceIdentifier{
						Group:    "operator.open-cluster-management.io",
						Resource: "klusterlets",
						Name:     "klusterlet",
					},
					UpdateStrategy: &workv1.UpdateStrategy{Type: workv1.UpdateStrategyTypeReadOnly},
				},
				{
					ResourceIdentifier: workv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: "open-cluster-management",
						Name:      "klusterlet",
					},
					UpdateStrategy: &workv1.UpdateStrategy{Type: workv1.UpdateStrategyTypeReadOnly},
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
					if closed == "" || closed != work.Annotations[appliedRequestKey] ||
						work.Annotations[migrationWindowActive] != "" ||
						!sourceWorkAllReadOnly(work) {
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
						ResourceIdentifier: workv1.ResourceIdentifier{
							Group:     "",
							Resource:  "secrets",
							Namespace: "open-cluster-management-agent",
							Name:      req.BootstrapSecret,
						},
						UpdateStrategy: nil,
					},
					{
						ResourceIdentifier: workv1.ResourceIdentifier{
							Group:    "operator.open-cluster-management.io",
							Resource: "klusterlets",
							Name:     "klusterlet",
						},
						UpdateStrategy: nil,
					},
					{
						ResourceIdentifier: workv1.ResourceIdentifier{
							Group:     "apps",
							Resource:  "deployments",
							Namespace: "open-cluster-management",
							Name:      "klusterlet",
						},
						UpdateStrategy: &workv1.UpdateStrategy{Type: workv1.UpdateStrategyTypeReadOnly},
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
	err = c.Get(
		context.Background(),
		types.NamespacedName{Name: "bootstrap-hub2", Namespace: "multicluster-engine"},
		secret,
	)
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
	path := []string{
		"spec",
		"registrationConfiguration",
		"bootstrapKubeConfigs",
		"localSecretsConfig",
		"kubeConfigSecrets",
	}
	ref := func(name string) interface{} { return map[string]interface{}{"name": name} }
	initial := []interface{}{
		ref(currentHubBootstrapKubeconfigName),
		ref("other-1"),
		ref("target"),
		ref("other-2"),
		ref("target"),
	}
	require.NoError(t, unstructured.SetNestedSlice(kl.Object, initial, path...), "seed pre-existing references")
	for i := 0; i < 2; i++ {
		require.NoError(t, applyMigrationRegistrationConfig(kl, "target"), "prepare registration on attempt %d", i+1)
		refs, _, err := unstructured.NestedSlice(kl.Object, path...)
		require.NoError(t, err, "read prepared references")
		require.Equal(
			t,
			[]interface{}{ref("target"), ref("other-1"), ref("other-2"), ref(currentHubBootstrapKubeconfigName)},
			refs,
			"preserve fallback order without duplicates",
		)
	}
}

func TestInvalidSourceCredentialRejectsBatchBeforeFirstWrite(t *testing.T) {
	for _, bad := range []string{"missing", "invalid-base64"} {
		t.Run(bad, func(t *testing.T) {
			work := newTestKlusterletWork("two", "uid-two")
			if bad == "missing" {
				work.Spec.Workload.Manifests = work.Spec.Workload.Manifests[:2]
			} else {
				work.Spec.Workload.Manifests[2].Raw = []byte(
					`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-hub-kubeconfig",` +
						`"namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"%%%"}}`,
				)
			}
			c := fake.NewClientBuilder().WithScheme(configs.GetRuntimeScheme()).WithObjects(newTestMCH("5.0.0"),
				newTestCluster("one"), newTestCluster("two"), newTestKlusterletWork("one", "uid-one"), work).Build()
			s := &MigrationSourceSyncer{client: c}
			secret := newTestBootstrapSecret("hub2")
			err := s.initializing(
				context.Background(),
				&migration.MigrationSourceBundle{
					MigrationId:     "batch",
					ToHub:           "hub2",
					ManagedClusters: []string{"one", "two"},
					BootstrapSecret: secret,
				},
			)
			require.ErrorContains(t, err, "source work preflight failed", "reject the second work during preflight")
			err = c.Get(context.Background(), client.ObjectKeyFromObject(secret), &corev1.Secret{})
			require.True(t, apierrors.IsNotFound(err), "no shared Secret should have been created")
		})
	}
}

func TestBatchRequestsPublishedBeforeWaitingForAcknowledgement(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(configs.GetRuntimeScheme()).WithObjects(newTestMCH("5.0.0"),
		newTestCluster(
			"one",
		), newTestCluster("two"), newTestKlusterletWork("one", "uid-one"), newTestKlusterletWork("two", "uid-two")).
		Build()
	s := &MigrationSourceSyncer{client: c}
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "batch",
		ToHub:           "hub2",
		ManagedClusters: []string{"one", "two"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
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
	ctx, cancel := context.WithTimeout(
		withExpireTime(context.Background(), time.Now().Add(5*time.Minute)),
		1200*time.Millisecond,
	)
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
	_, _, err := syncer.checkMigrationSourceWorkApplied(ctx, c, "spoke-1", evt, evt.BootstrapSecret, "")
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
	require.Empty(
		t,
		restored.Annotations[migrationWindowActive],
		"rollback must close active migration window cleanly before restoring baseline",
	)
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
	raw := []byte(
		`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-hub2",` +
			`"namespace":"open-cluster-management-agent","labels":{"keep":"true"}},"data":{"other":"YWJj"}}`,
	)
	w.Spec.Workload.Manifests = append(
		w.Spec.Workload.Manifests,
		workv1.Manifest{RawExtension: runtime.RawExtension{Raw: raw}},
	)
	c := fake.NewClientBuilder().WithScheme(configs.GetRuntimeScheme()).WithObjects(w).Build()
	s := &MigrationSourceSyncer{client: c}
	evt := &migration.MigrationSourceBundle{MigrationId: "id"}
	_, _, err := s.prepareMigrationSourceWork(ctx, "spoke", evt, newTestBootstrapSecret("hub2"))
	require.NoError(t, err, "prepare existing target")
	require.NoError(t, s.restoreMigrationSourceWork(ctx, "spoke", evt), "restore existing target")
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke"), w), "read restored target")
	require.JSONEq(
		t,
		string(raw),
		string(w.Spec.Workload.Manifests[3].Raw),
		"keep labels, other data and missing original kubeconfig",
	)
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
	err := s.rollbackInitializing(
		ctx,
		&migration.MigrationSourceBundle{MigrationId: "id", ManagedClusters: []string{"bad", "good"}, ToHub: "hub2"},
	)
	require.ErrorContains(t, err, "decode migration baseline for cluster bad")
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "bad"}, bad))
	require.Contains(t, bad.Annotations, apiconstants.DisableAutoImportAnnotation, "failed cluster must remain paused")
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "good"}, good))
	require.NotContains(
		t,
		good.Annotations,
		apiconstants.DisableAutoImportAnnotation,
		"healthy cluster must finish cleanup",
	)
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

func newScopedTestSyncer(t *testing.T, objs ...client.Object) (*MigrationSourceSyncer, client.Client) {
	t.Helper()
	c := fake.NewClientBuilder().
		WithScheme(configs.GetRuntimeScheme()).
		WithObjects(objs...).
		WithInterceptorFuncs(simulatedScopedControllerInterceptor()).
		Build()
	return &MigrationSourceSyncer{client: c, clusterErrors: map[string]string{}}, c
}

func markWorkApplied(t *testing.T, ctx context.Context, c client.Client, cluster string, gen int64) {
	t.Helper()
	w := &workv1.ManifestWork{}
	require.NoError(t, c.Get(ctx, sourceWorkKey(cluster), w))
	w.Generation = gen
	w.Status.Conditions = []metav1.Condition{{
		Type: workv1.WorkApplied, Status: metav1.ConditionTrue, ObservedGeneration: gen, LastTransitionTime: metav1.Now(),
	}}
	require.NoError(t, c.Update(ctx, w))
}

func TestWindowAckBudgetScalesWithBatchSize(t *testing.T) {
	require.Equal(t, windowAckTimeout+windowAckPerCluster, windowAckBudget(0))
	require.Equal(t, windowAckTimeout+windowAckPerCluster, windowAckBudget(1))
	require.Greater(t, windowAckBudget(20), windowAckBudget(1), "larger batches get more acknowledgement time")
	require.Equal(t, maxWindowAckTimeout, windowAckBudget(500), "the budget is capped")
}

func TestRegisteringRenewsWindowOpenedDuringInitializing(t *testing.T) {
	s, c := newScopedTestSyncer(
		t,
		newTestMCH("5.0.0"),
		newTestCluster("spoke-1"),
		newTestKlusterletWork("spoke-1", "uid-1"),
	)
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "mig-renew",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	// Initializing has a short deadline, so its window ends long before Registering's.
	initCtx := withExpireTime(context.Background(), time.Now().Add(90*time.Second))
	require.NoError(t, s.initializing(initCtx, evt))
	mc := &clusterv1.ManagedCluster{}
	require.NoError(t, c.Get(initCtx, client.ObjectKey{Name: "spoke-1"}, mc))
	initialExpiry, ok := requestExpiresAt(mc.Annotations[migrationWindowRequest])
	require.True(t, ok)

	markWorkApplied(t, initCtx, c, "spoke-1", 2)
	regCtx := withExpireTime(context.Background(), time.Now().Add(10*time.Minute))
	require.NoError(t, s.registering(regCtx, evt))

	w := &workv1.ManifestWork{}
	require.NoError(t, c.Get(regCtx, sourceWorkKey("spoke-1"), w))
	closedExpiry, ok := requestExpiresAt(w.Annotations[migrationWindowClosed])
	require.True(t, ok)
	require.True(t, closedExpiry.After(initialExpiry.Add(5*time.Minute)),
		"registering must extend the window to its own deadline (initial %s, closed %s)", initialExpiry, closedExpiry)
	require.NoError(t, c.Get(regCtx, client.ObjectKey{Name: "spoke-1"}, mc))
	require.False(t, mc.Spec.HubAcceptsClient)
}

func TestRenewMigrationWindowRejectsPayloadDriftAndForeignRequests(t *testing.T) {
	ctx := context.Background()
	work := newTestKlusterletWork("spoke", "uid")
	now := time.Now().UTC()
	raw, err := newMigrationWindowRequest(work, "ours", "bootstrap-hub2", now.Add(time.Minute), now)
	require.NoError(t, err)
	mc := newTestCluster("spoke")
	mc.Annotations = map[string]string{migrationWindowOptIn: "true", migrationWindowRequest: raw}
	c := fake.NewClientBuilder().WithScheme(configs.GetRuntimeScheme()).WithObjects(mc, work).Build()
	s := &MigrationSourceSyncer{client: c}

	renewed, err := s.renewMigrationWindow(ctx, c, "spoke", "ours", now.Add(10*time.Minute), now)
	require.NoError(t, err)
	require.NotEqual(t, raw, renewed, "a later deadline produces a new request")

	_, err = s.renewMigrationWindow(ctx, c, "spoke", "theirs", now.Add(10*time.Minute), now)
	require.ErrorContains(t, err, "foreign migration request")

	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke"), work))
	work.Spec.Workload.Manifests = work.Spec.Workload.Manifests[:2]
	require.NoError(t, c.Update(ctx, work))
	_, err = s.renewMigrationWindow(ctx, c, "spoke", "ours", now.Add(20*time.Minute), now)
	require.ErrorContains(t, err, "payload changed")
}

func TestInitializingFailsFastOnUnreadableMCHVersion(t *testing.T) {
	for _, version := range []string{"", "unknown"} {
		t.Run("version="+version, func(t *testing.T) {
			s, c := newScopedTestSyncer(
				t,
				newTestMCH(version),
				newTestCluster("spoke-1"),
				newTestKlusterletWork("spoke-1", "uid-1"),
			)
			evt := &migration.MigrationSourceBundle{
				MigrationId:     "mig",
				ToHub:           "hub2",
				ManagedClusters: []string{"spoke-1"},
				BootstrapSecret: newTestBootstrapSecret("hub2"),
			}
			err := s.initializing(withExpireTime(context.Background(), time.Now().Add(time.Minute)), evt)
			require.ErrorContains(t, err, "cannot determine the ACM version")
			mc := &clusterv1.ManagedCluster{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "spoke-1"}, mc))
			require.Empty(t, mc.Annotations, "no path is chosen, so nothing is written")
		})
	}
}

func TestInitializingRejectsTargetHubNamesThatCollideWithSpokeSecrets(t *testing.T) {
	for _, hub := range []string{"hub-kubeconfig-current-hub", "hub-kubeconfig"} {
		t.Run(hub, func(t *testing.T) {
			s, c := newScopedTestSyncer(
				t,
				newTestMCH("5.0.0"),
				newTestCluster("spoke-1"),
				newTestKlusterletWork("spoke-1", "uid-1"),
			)
			secret := newTestBootstrapSecret(hub)
			evt := &migration.MigrationSourceBundle{
				MigrationId:     "mig",
				ToHub:           hub,
				ManagedClusters: []string{"spoke-1"},
				BootstrapSecret: secret,
			}
			err := s.initializing(withExpireTime(context.Background(), time.Now().Add(time.Minute)), evt)
			require.ErrorContains(t, err, "reserved bootstrap Secret name")
			err = c.Get(context.Background(), client.ObjectKeyFromObject(secret), &corev1.Secret{})
			require.True(t, apierrors.IsNotFound(err), "reject before any write")
		})
	}
}

func TestInitializingWaitsForReadOnlyKlusterletBeforeStaging(t *testing.T) {
	work := newTestKlusterletWork("spoke-1", "uid-1")
	work.Spec.ManifestConfigs = nil // the import controller has not locked the work yet
	s, c := newScopedTestSyncer(t, newTestMCH("5.0.0"), newTestCluster("spoke-1"), work)
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "mig",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	ctx, cancel := context.WithTimeout(
		withExpireTime(context.Background(), time.Now().Add(time.Minute)),
		800*time.Millisecond,
	)
	defer cancel()
	err := s.initializing(ctx, evt)
	require.ErrorContains(t, err, "ReadOnly under disable-auto-import")
	got := &workv1.ManifestWork{}
	require.NoError(t, c.Get(context.Background(), sourceWorkKey("spoke-1"), got))
	require.Empty(t, got.Annotations[migrationWorkBaselineAnnotation], "nothing is staged into a writable work")
}

func TestPreparedTargetSecretIsExplicitlyReadOnly(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().
		WithScheme(configs.GetRuntimeScheme()).
		WithObjects(newTestKlusterletWork("spoke", "uid")).
		Build()
	s := &MigrationSourceSyncer{client: c}
	work, _, err := s.prepareMigrationSourceWork(
		ctx,
		"spoke",
		&migration.MigrationSourceBundle{MigrationId: "id"},
		newTestBootstrapSecret("hub2"),
	)
	require.NoError(t, err)
	found := false
	for _, cfg := range work.Spec.ManifestConfigs {
		if cfg.ResourceIdentifier.Resource == "secrets" && cfg.ResourceIdentifier.Name == "bootstrap-hub2" {
			found = true
			require.NotNil(t, cfg.UpdateStrategy)
			require.Equal(t, workv1.UpdateStrategyTypeReadOnly, cfg.UpdateStrategy.Type)
		}
	}
	require.True(t, found, "the staged target Secret must not default to writable")

	require.NoError(t, s.restoreMigrationSourceWork(ctx, "spoke", &migration.MigrationSourceBundle{MigrationId: "id"}))
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke"), work))
	for _, cfg := range work.Spec.ManifestConfigs {
		require.NotEqual(t, "bootstrap-hub2", cfg.ResourceIdentifier.Name, "rollback drops the strategy with the Secret")
	}
}

func TestExistingCurrentHubSecretSurvivesRollback(t *testing.T) {
	ctx := context.Background()
	w := newTestKlusterletWork("spoke", "uid")
	original := []byte(
		`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-hub-kubeconfig-current-hub",` +
			`"namespace":"open-cluster-management-agent","labels":{"keep":"true"}},"data":{"kubeconfig":"b3JpZ2luYWw=",` +
			`"extra":"eA=="}}`,
	)
	w.Spec.Workload.Manifests = append(
		w.Spec.Workload.Manifests,
		workv1.Manifest{RawExtension: runtime.RawExtension{Raw: original}},
	)
	c := fake.NewClientBuilder().WithScheme(configs.GetRuntimeScheme()).WithObjects(w).Build()
	s := &MigrationSourceSyncer{client: c}
	evt := &migration.MigrationSourceBundle{MigrationId: "id"}
	_, _, err := s.prepareMigrationSourceWork(ctx, "spoke", evt, newTestBootstrapSecret("hub2"))
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke"), w))
	require.NotEqual(
		t,
		string(original),
		string(w.Spec.Workload.Manifests[3].Raw),
		"prepare replaces the current-hub Secret",
	)

	require.NoError(t, s.restoreMigrationSourceWork(ctx, "spoke", evt))
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke"), w))
	objs, _, err := decodeSourceWork(w)
	require.NoError(t, err)
	idx := secretManifestIndex(objs, currentHubBootstrapKubeconfigName)
	require.GreaterOrEqual(t, idx, 0, "a pre-existing current-hub Secret is kept")
	require.JSONEq(
		t,
		string(original),
		string(w.Spec.Workload.Manifests[idx].Raw),
		"restore its kubeconfig, labels and extra data",
	)
	require.Equal(t, -1, secretManifestIndex(objs, "bootstrap-hub2"), "the added target Secret is removed")
}

func TestStaleBaselineFromFinishedMigrationIsReplaced(t *testing.T) {
	work := newTestKlusterletWork("spoke-1", "uid-1")
	work.Annotations = map[string]string{
		migrationWorkBaselineAnnotation: `{"migrationID":"old","bootstrapSecretName":"bootstrap-old"}`,
		migrationWorkAppliedAnnotation:  sourceWorkAppliedValue("old", 1),
	}
	mc := newTestCluster("spoke-1")
	mc.Annotations = map[string]string{sourceMigrationMode: modeRecord("old", true)}
	s, c := newScopedTestSyncer(t, newTestMCH("5.0.0"), mc, work)
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "new",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	require.NoError(t, s.initializing(withExpireTime(context.Background(), time.Now().Add(time.Minute)), evt))

	got := &workv1.ManifestWork{}
	require.NoError(t, c.Get(context.Background(), sourceWorkKey("spoke-1"), got))
	var base sourceWorkBaseline
	require.NoError(t, json.Unmarshal([]byte(got.Annotations[migrationWorkBaselineAnnotation]), &base))
	require.Equal(t, "new", base.MigrationID, "the finished migration's baseline is replaced")
	require.Empty(t, got.Annotations[migrationWorkAppliedAnnotation], "the finished migration's applied record is dropped")
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "spoke-1"}, mc))
	require.Equal(t, modeRecord("new", true), mc.Annotations[sourceMigrationMode])
}

func TestForeignBaselineWithoutAppliedRecordStillConflicts(t *testing.T) {
	work := newTestKlusterletWork("spoke-1", "uid-1")
	work.Annotations = map[string]string{migrationWorkBaselineAnnotation: `{"migrationID":"old"}`}
	s, _ := newScopedTestSyncer(t, newTestMCH("5.0.0"), newTestCluster("spoke-1"), work)
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "new",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	err := s.initializing(withExpireTime(context.Background(), time.Now().Add(time.Minute)), evt)
	require.ErrorContains(
		t,
		err,
		"conflicting migration baseline",
		"it may be the only copy of the original configuration",
	)
}

func TestForeignWindowRequestIsNeverOverwritten(t *testing.T) {
	mc := newTestCluster("spoke-1")
	foreign := `{"version":"v1","migrationID":"crashed"}`
	mc.Annotations = map[string]string{migrationWindowRequest: foreign}
	s, c := newScopedTestSyncer(t, newTestMCH("5.0.0"), mc, newTestKlusterletWork("spoke-1", "uid-1"))
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "new",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	err := s.initializing(withExpireTime(context.Background(), time.Now().Add(time.Minute)), evt)
	require.ErrorContains(t, err, "foreign migration request")
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "spoke-1"}, mc))
	require.Equal(t, foreign, mc.Annotations[migrationWindowRequest])
	require.NotContains(t, mc.Annotations, apiconstants.DisableAutoImportAnnotation, "preflight rejects before any write")
	w := &workv1.ManifestWork{}
	require.NoError(t, c.Get(context.Background(), sourceWorkKey("spoke-1"), w))
	require.Empty(t, w.Annotations[migrationWorkBaselineAnnotation], "nothing is staged into the work")
}

func TestCleaningClearsSourceMarkersAfterCutover(t *testing.T) {
	s, c := newScopedTestSyncer(
		t,
		newTestMCH("5.0.0"),
		newTestCluster("spoke-1"),
		newTestKlusterletWork("spoke-1", "uid-1"),
	)
	ctx := withExpireTime(context.Background(), time.Now().Add(5*time.Minute))
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "mig-clean",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	require.NoError(t, s.initializing(ctx, evt))
	markWorkApplied(t, ctx, c, "spoke-1", 2)
	require.NoError(t, s.registering(ctx, evt))

	require.NoError(t, s.clearMigrationSourceMarkers(ctx, "spoke-1", "mig-clean"))
	w := &workv1.ManifestWork{}
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke-1"), w))
	require.NotContains(t, w.Annotations, migrationWorkBaselineAnnotation)
	require.NotContains(t, w.Annotations, migrationWorkAppliedAnnotation)
	require.NotContains(t, w.Annotations, appliedRequestKey)
	mc := &clusterv1.ManagedCluster{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "spoke-1"}, mc))
	require.NotContains(t, mc.Annotations, sourceMigrationMode)

	// Markers of a different migration are left alone.
	w.Annotations[migrationWorkBaselineAnnotation] = `{"migrationID":"other"}`
	require.NoError(t, c.Update(ctx, w))
	require.NoError(t, s.clearMigrationSourceMarkers(ctx, "spoke-1", "mig-clean"))
	require.NoError(t, c.Get(ctx, sourceWorkKey("spoke-1"), w))
	require.Contains(t, w.Annotations, migrationWorkBaselineAnnotation)
}

func TestAppliedGateReportsLastErrorPerCluster(t *testing.T) {
	s, _ := newScopedTestSyncer(
		t,
		newTestMCH("5.0.0"),
		newTestCluster("spoke-1"),
		newTestKlusterletWork("spoke-1", "uid-1"),
		newTestBootstrapSecret("hub2"),
	)
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "mig-gate",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	ctx := withExpireTime(context.Background(), time.Now().Add(5*time.Minute))
	require.NoError(t, s.initializing(ctx, evt))
	// The work never reports Applied; the gate must keep the cluster's error after the poll ends.
	shortCtx := withExpireTime(
		context.Background(),
		time.Now().Add(baseCutoverReserve+perClusterCutoverReserve+1500*time.Millisecond),
	)
	_, _, err := s.waitForMigrationSourceWorksApplied(shortCtx, evt, nil)
	require.ErrorContains(t, err, "has not applied generation")
	require.Contains(t, s.clusterErrors["spoke-1"], "has not applied generation")
}

func TestAppliedGateClearsStaleClusterErrors(t *testing.T) {
	ctx := withExpireTime(context.Background(), time.Now().Add(5*time.Minute))
	s, c := newScopedTestSyncer(
		t,
		newTestMCH("5.0.0"),
		newTestCluster("spoke-1"),
		newTestKlusterletWork("spoke-1", "uid-1"),
	)
	evt := &migration.MigrationSourceBundle{
		MigrationId:     "mig",
		ToHub:           "hub2",
		ManagedClusters: []string{"spoke-1"},
		BootstrapSecret: newTestBootstrapSecret("hub2"),
	}
	require.NoError(t, s.initializing(ctx, evt))
	markWorkApplied(t, ctx, c, "spoke-1", 2)
	// The syncer is long-lived: errors from an earlier migration or a cluster that is
	// not in this batch must not leak into this gate or its status.
	s.clusterErrors = map[string]string{"old-cluster": "old failure", "spoke-1": "stale failure"}
	_, _, err := s.waitForMigrationSourceWorksApplied(ctx, evt, nil)
	require.NoError(t, err)
	require.NotContains(t, s.clusterErrors, "old-cluster")
	require.NotContains(t, s.clusterErrors, "spoke-1")
}
