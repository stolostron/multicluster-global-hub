// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package transporter

import (
	"context"
	"net/http"
	"testing"

	kafkav1beta2 "github.com/RedHatInsights/strimzi-client-go/apis/kafka.strimzi.io/v1beta2"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	operatorv1alpha4 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	operatorconfig "github.com/stolostron/multicluster-global-hub/operator/pkg/config"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/controllers/transporter/protocol"
	"github.com/stolostron/multicluster-global-hub/pkg/constants"
	"github.com/stolostron/multicluster-global-hub/pkg/utils"
)

func TestDeployingSourceHubs(t *testing.T) {
	t.Parallel()

	list := &migrationv1alpha1.ManagedClusterMigrationList{
		Items: []migrationv1alpha1.ManagedClusterMigration{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "active"},
				Spec:       migrationv1alpha1.ManagedClusterMigrationSpec{From: "hub1"},
				Status:     migrationv1alpha1.ManagedClusterMigrationStatus{Phase: migrationv1alpha1.PhaseDeploying},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "done"},
				Spec:       migrationv1alpha1.ManagedClusterMigrationSpec{From: "hub2"},
				Status:     migrationv1alpha1.ManagedClusterMigrationStatus{Phase: migrationv1alpha1.PhaseCompleted},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "deleted",
					DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
				},
				Spec:   migrationv1alpha1.ManagedClusterMigrationSpec{From: "hub3"},
				Status: migrationv1alpha1.ManagedClusterMigrationStatus{Phase: migrationv1alpha1.PhaseDeploying},
			},
		},
	}

	got := deployingSourceHubs(list)
	if len(got) != 1 {
		t.Fatalf("deployingSourceHubs() len = %d, want 1", len(got))
	}
	if _, ok := got["hub1"]; !ok {
		t.Fatalf("deployingSourceHubs() = %#v, want hub1 only", got)
	}
}

func TestAddDeployingSourceHub(t *testing.T) {
	t.Parallel()

	needed := make(map[string]struct{})
	addDeployingSourceHub(needed, nil)
	if len(needed) != 0 {
		t.Fatalf("addDeployingSourceHub(nil) len = %d, want 0", len(needed))
	}

	addDeployingSourceHub(needed, &migrationv1alpha1.ManagedClusterMigration{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "deleted",
			DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
		},
		Spec:   migrationv1alpha1.ManagedClusterMigrationSpec{From: "hub1"},
		Status: migrationv1alpha1.ManagedClusterMigrationStatus{Phase: migrationv1alpha1.PhaseDeploying},
	})
	if len(needed) != 0 {
		t.Fatalf("addDeployingSourceHub(deleted) len = %d, want 0", len(needed))
	}
}

func TestHubsToSyncForMigrationEmptyTrigger(t *testing.T) {
	t.Parallel()

	needed := map[string]struct{}{"hub1": {}}
	got := hubsToSyncForMigration("", needed)
	if len(got) != 1 {
		t.Fatalf("hubsToSyncForMigration(\"\") len = %d, want 1", len(got))
	}
}

func TestHubsToSyncForMigration(t *testing.T) {
	t.Parallel()

	needed := map[string]struct{}{
		"hub1": {},
		"hub2": {},
	}
	got := hubsToSyncForMigration("hub3", needed)
	if len(got) != 3 {
		t.Fatalf("hubsToSyncForMigration() len = %d, want 3", len(got))
	}
}

func TestManagedHubFromKafkaUser(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		user    *kafkav1beta2.KafkaUser
		wantHub string
		wantOK  bool
	}{
		{
			name:    "managed hub user",
			user:    &kafkav1beta2.KafkaUser{ObjectMeta: metav1.ObjectMeta{Name: "hub1-kafka-user"}},
			wantHub: "hub1",
			wantOK:  true,
		},
		{
			name:   "global hub user skipped",
			user:   &kafkav1beta2.KafkaUser{ObjectMeta: metav1.ObjectMeta{Name: protocol.DefaultGlobalHubKafkaUserName}},
			wantOK: false,
		},
		{
			name:   "non kafka-user skipped",
			user:   &kafkav1beta2.KafkaUser{ObjectMeta: metav1.ObjectMeta{Name: "other-user"}},
			wantOK: false,
		},
		{
			name:   "local cluster skipped",
			user:   &kafkav1beta2.KafkaUser{ObjectMeta: metav1.ObjectMeta{Name: constants.LocalClusterName + "-kafka-user"}},
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotHub, gotOK := managedHubFromKafkaUser(tt.user)
			if gotHub != tt.wantHub || gotOK != tt.wantOK {
				t.Fatalf("managedHubFromKafkaUser() = (%q, %v), want (%q, %v)", gotHub, gotOK, tt.wantHub, tt.wantOK)
			}
		})
	}
}

func TestMigrationACLReconcilerReconcileSkipsBYO(t *testing.T) {
	originalBYO := operatorconfig.IsBYOKafka()
	t.Cleanup(func() { operatorconfig.SetBYOKafka(originalBYO) })
	operatorconfig.SetBYOKafka(true)

	reconciler := &MigrationACLReconciler{}
	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: clientObjectKey("test-ns", "migration-1"),
	})
	if err != nil {
		t.Fatalf("Reconcile() BYO skip error = %v", err)
	}
}

func TestMigrationACLReconcilerReconcileNotFound(t *testing.T) {
	originalBYO := operatorconfig.IsBYOKafka()
	t.Cleanup(func() { operatorconfig.SetBYOKafka(originalBYO) })
	operatorconfig.SetBYOKafka(false)
	operatorconfig.SetMigrationTopic("gh-migration")
	// global hub resources are only honored in the operator namespace
	t.Setenv("POD_NAMESPACE", "test-ns")

	scheme := runtime.NewScheme()
	if err := operatorv1alpha4.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(MulticlusterGlobalHub) error = %v", err)
	}
	if err := migrationv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(ManagedClusterMigration) error = %v", err)
	}
	if err := kafkav1beta2.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(KafkaUser) error = %v", err)
	}

	mgh := &operatorv1alpha4.MulticlusterGlobalHub{
		ObjectMeta: metav1.ObjectMeta{Name: "mgh", Namespace: "test-ns"},
	}
	kafkaUser := &kafkav1beta2.KafkaUser{
		ObjectMeta: metav1.ObjectMeta{Name: "hub1-kafka-user", Namespace: "test-ns"},
		Spec: &kafkav1beta2.KafkaUserSpec{
			Authorization: simpleKafkaUserAuthorization(
				utils.WriteTopicACL("gh-migration"),
			),
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(mgh, kafkaUser).
		Build()

	reconciler := &MigrationACLReconciler{
		mgr:    &migrationACLReconcilerMockManager{client: fakeClient},
		Client: fakeClient,
	}
	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: clientObjectKey("test-ns", "missing"),
	})
	if err != nil {
		t.Fatalf("Reconcile() missing migration should succeed, got %v", err)
	}

	updated := &kafkav1beta2.KafkaUser{}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(kafkaUser), updated); err != nil {
		t.Fatalf("get updated kafka user: %v", err)
	}
	if updated.Spec.Authorization != nil {
		for _, acl := range updated.Spec.Authorization.Acls {
			if utils.GenerateACLKey(acl) == utils.GenerateACLKey(utils.WriteTopicACL("gh-migration")) {
				t.Fatal("expected migration write ACL to be revoked after migration deletion")
			}
		}
	}
}

func TestMigrationACLReconcilerReconcileDeployingGrantsACL(t *testing.T) {
	originalBYO := operatorconfig.IsBYOKafka()
	t.Cleanup(func() { operatorconfig.SetBYOKafka(originalBYO) })
	operatorconfig.SetBYOKafka(false)
	operatorconfig.SetMigrationTopic("gh-migration")

	_, fakeClient, _, kafkaUser := newMigrationACLReconcilerFixtures(t)
	migration := &migrationv1alpha1.ManagedClusterMigration{
		ObjectMeta: metav1.ObjectMeta{Name: "migration-1", Namespace: "test-ns"},
		Spec:       migrationv1alpha1.ManagedClusterMigrationSpec{From: "hub1", To: "hub2"},
		Status:     migrationv1alpha1.ManagedClusterMigrationStatus{Phase: migrationv1alpha1.PhaseDeploying},
	}
	if err := fakeClient.Create(context.Background(), migration); err != nil {
		t.Fatalf("create migration: %v", err)
	}

	reconciler := &MigrationACLReconciler{
		mgr:    &migrationACLReconcilerMockManager{client: fakeClient},
		Client: fakeClient,
	}
	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: clientObjectKey("test-ns", "migration-1"),
	})
	if err != nil {
		t.Fatalf("Reconcile() deploying migration error = %v", err)
	}

	updated := &kafkav1beta2.KafkaUser{}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(kafkaUser), updated); err != nil {
		t.Fatalf("get updated kafka user: %v", err)
	}
	wantKey := utils.GenerateACLKey(utils.WriteTopicACL("gh-migration"))
	found := false
	for _, acl := range updated.Spec.Authorization.Acls {
		if utils.GenerateACLKey(acl) == wantKey {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected migration write ACL to be granted for deploying migration")
	}
}

func TestMigrationACLReconcilerReconcileCompletedRevokesACL(t *testing.T) {
	originalBYO := operatorconfig.IsBYOKafka()
	t.Cleanup(func() { operatorconfig.SetBYOKafka(originalBYO) })
	operatorconfig.SetBYOKafka(false)
	operatorconfig.SetMigrationTopic("gh-migration")

	scheme, fakeClient, _, kafkaUser := newMigrationACLReconcilerFixtures(t)
	_ = scheme
	kafkaUser.Spec.Authorization.Acls = []kafkav1beta2.KafkaUserSpecAuthorizationAclsElem{
		utils.WriteTopicACL("gh-migration"),
	}
	if err := fakeClient.Update(context.Background(), kafkaUser); err != nil {
		t.Fatalf("update kafka user with migration ACL: %v", err)
	}

	migration := &migrationv1alpha1.ManagedClusterMigration{
		ObjectMeta: metav1.ObjectMeta{Name: "migration-1", Namespace: "test-ns"},
		Spec:       migrationv1alpha1.ManagedClusterMigrationSpec{From: "hub1", To: "hub2"},
		Status:     migrationv1alpha1.ManagedClusterMigrationStatus{Phase: migrationv1alpha1.PhaseCompleted},
	}
	if err := fakeClient.Create(context.Background(), migration); err != nil {
		t.Fatalf("create migration: %v", err)
	}

	reconciler := &MigrationACLReconciler{
		mgr:    &migrationACLReconcilerMockManager{client: fakeClient},
		Client: fakeClient,
	}
	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: clientObjectKey("test-ns", "migration-1"),
	})
	if err != nil {
		t.Fatalf("Reconcile() completed migration error = %v", err)
	}

	updated := &kafkav1beta2.KafkaUser{}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(kafkaUser), updated); err != nil {
		t.Fatalf("get updated kafka user: %v", err)
	}
	if updated.Spec.Authorization != nil {
		for _, acl := range updated.Spec.Authorization.Acls {
			if utils.GenerateACLKey(acl) == utils.GenerateACLKey(utils.WriteTopicACL("gh-migration")) {
				t.Fatal("expected migration write ACL to be revoked after migration completed")
			}
		}
	}
}

func TestMigrationACLReconcilerReconcileSkipsPausedMGH(t *testing.T) {
	originalBYO := operatorconfig.IsBYOKafka()
	t.Cleanup(func() { operatorconfig.SetBYOKafka(originalBYO) })
	operatorconfig.SetBYOKafka(false)

	_, fakeClient, mgh, _ := newMigrationACLReconcilerFixtures(t)
	mgh.Annotations = map[string]string{"mgh-pause": "true"}
	if err := fakeClient.Update(context.Background(), mgh); err != nil {
		t.Fatalf("update paused mgh: %v", err)
	}

	reconciler := &MigrationACLReconciler{
		mgr:    &migrationACLReconcilerMockManager{client: fakeClient},
		Client: fakeClient,
	}
	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: clientObjectKey("test-ns", "migration-1"),
	})
	if err != nil {
		t.Fatalf("Reconcile() paused mgh should succeed, got %v", err)
	}
}

// TestMigrationACLReconcilerIgnoresMigrationOutsideGlobalHubNamespace covers CVE-2026-133354:
// a namespace tenant can create a ManagedClusterMigration in its own namespace through
// OLM-aggregated edit rights. Before the fix, reconciling it revoked the migration write ACL of
// the hub named in spec.from (breaking a real migration) and granted migration-topic read to the
// hubs named in spec.from/spec.to.
func TestMigrationACLReconcilerIgnoresMigrationOutsideGlobalHubNamespace(t *testing.T) {
	originalBYO := operatorconfig.IsBYOKafka()
	t.Cleanup(func() { operatorconfig.SetBYOKafka(originalBYO) })
	operatorconfig.SetBYOKafka(false)
	operatorconfig.SetMigrationTopic("gh-migration")

	_, fakeClient, _, kafkaUser := newMigrationACLReconcilerFixtures(t)
	ctx := context.Background()

	// a real migration in the global hub namespace is deploying from hub1, so hub1 holds the
	// migration write ACL
	kafkaUser.Spec.Authorization.Acls = append(kafkaUser.Spec.Authorization.Acls,
		utils.WriteTopicACL("gh-migration"))
	if err := fakeClient.Update(ctx, kafkaUser); err != nil {
		t.Fatalf("update kafka user with migration ACL: %v", err)
	}
	if err := fakeClient.Create(ctx, &migrationv1alpha1.ManagedClusterMigration{
		ObjectMeta: metav1.ObjectMeta{Name: "real-migration", Namespace: "test-ns"},
		Spec:       migrationv1alpha1.ManagedClusterMigrationSpec{From: "hub1", To: "hub3"},
		Status:     migrationv1alpha1.ManagedClusterMigrationStatus{Phase: migrationv1alpha1.PhaseDeploying},
	}); err != nil {
		t.Fatalf("create real migration: %v", err)
	}

	// the tenant creates its own migration naming hub1 and hub2; it cannot set status
	if err := fakeClient.Create(ctx, &migrationv1alpha1.ManagedClusterMigration{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-migration", Namespace: "tenant-ns"},
		Spec:       migrationv1alpha1.ManagedClusterMigrationSpec{From: "hub1", To: "hub2"},
	}); err != nil {
		t.Fatalf("create tenant migration: %v", err)
	}

	reconciler := &MigrationACLReconciler{
		mgr:    &migrationACLReconcilerMockManager{client: fakeClient},
		Client: fakeClient,
	}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: clientObjectKey("tenant-ns", "tenant-migration"),
	}); err != nil {
		t.Fatalf("Reconcile() tenant migration error = %v", err)
	}

	hub1 := &kafkav1beta2.KafkaUser{}
	if err := fakeClient.Get(ctx, clientObjectKey("test-ns", "hub1-kafka-user"), hub1); err != nil {
		t.Fatalf("get hub1 kafka user: %v", err)
	}
	if !hasACL(hub1, utils.WriteTopicACL("gh-migration")) {
		t.Fatal("tenant migration revoked the migration write ACL of hub1")
	}

	hub2 := &kafkav1beta2.KafkaUser{}
	if err := fakeClient.Get(ctx, clientObjectKey("test-ns", "hub2-kafka-user"), hub2); err != nil {
		t.Fatalf("get hub2 kafka user: %v", err)
	}
	if hasACL(hub2, utils.ReadTopicACL("gh-migration", false)) {
		t.Fatal("tenant migration granted the migration read ACL to hub2")
	}
}

func TestMigrationACLReconcilerPredicateRejectsOtherNamespaces(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "test-ns")

	tenant := &migrationv1alpha1.ManagedClusterMigration{
		ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "tenant-ns"},
	}
	own := &migrationv1alpha1.ManagedClusterMigration{
		ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "test-ns"},
	}
	if operatorconfig.OperatorNamespacePred.Create(event.CreateEvent{Object: tenant}) {
		t.Fatal("predicate accepted a ManagedClusterMigration outside the operator namespace")
	}
	if !operatorconfig.OperatorNamespacePred.Create(event.CreateEvent{Object: own}) {
		t.Fatal("predicate rejected a ManagedClusterMigration in the operator namespace")
	}
}

func hasACL(user *kafkav1beta2.KafkaUser, want kafkav1beta2.KafkaUserSpecAuthorizationAclsElem) bool {
	if user.Spec == nil || user.Spec.Authorization == nil {
		return false
	}
	wantKey := utils.GenerateACLKey(want)
	for _, acl := range user.Spec.Authorization.Acls {
		if utils.GenerateACLKey(acl) == wantKey {
			return true
		}
	}
	return false
}

func newMigrationACLReconcilerFixtures(
	t *testing.T,
) (*runtime.Scheme, client.Client, *operatorv1alpha4.MulticlusterGlobalHub, *kafkav1beta2.KafkaUser) {
	t.Helper()

	// global hub resources are only honored in the operator namespace
	t.Setenv("POD_NAMESPACE", "test-ns")

	scheme := runtime.NewScheme()
	if err := operatorv1alpha4.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(MulticlusterGlobalHub) error = %v", err)
	}
	if err := migrationv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(ManagedClusterMigration) error = %v", err)
	}
	if err := kafkav1beta2.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(KafkaUser) error = %v", err)
	}

	mgh := &operatorv1alpha4.MulticlusterGlobalHub{
		ObjectMeta: metav1.ObjectMeta{Name: "mgh", Namespace: "test-ns"},
	}
	kafkaUser := &kafkav1beta2.KafkaUser{
		ObjectMeta: metav1.ObjectMeta{Name: "hub1-kafka-user", Namespace: "test-ns"},
		Spec: &kafkav1beta2.KafkaUserSpec{
			Authorization: simpleKafkaUserAuthorization(
				utils.ReadTopicACL("gh-spec", false),
			),
		},
	}
	kafkaUser2 := &kafkav1beta2.KafkaUser{
		ObjectMeta: metav1.ObjectMeta{Name: "hub2-kafka-user", Namespace: "test-ns"},
		Spec: &kafkav1beta2.KafkaUserSpec{
			Authorization: simpleKafkaUserAuthorization(
				utils.ReadTopicACL("gh-spec", false),
			),
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(mgh, kafkaUser, kafkaUser2).
		Build()

	return scheme, fakeClient, mgh, kafkaUser
}

type migrationACLReconcilerMockManager struct {
	client client.Client
}

func (m *migrationACLReconcilerMockManager) Add(manager.Runnable) error { return nil }
func (m *migrationACLReconcilerMockManager) GetClient() client.Client   { return m.client }
func (m *migrationACLReconcilerMockManager) GetScheme() *runtime.Scheme { return nil }
func (m *migrationACLReconcilerMockManager) GetFieldIndexer() client.FieldIndexer {
	return nil
}
func (m *migrationACLReconcilerMockManager) GetCache() cache.Cache { return nil }
func (m *migrationACLReconcilerMockManager) GetEventRecorderFor(string) record.EventRecorder {
	return nil
}
func (m *migrationACLReconcilerMockManager) GetRESTMapper() meta.RESTMapper { return nil }
func (m *migrationACLReconcilerMockManager) GetAPIReader() client.Reader    { return nil }
func (m *migrationACLReconcilerMockManager) Start(context.Context) error    { return nil }
func (m *migrationACLReconcilerMockManager) GetWebhookServer() webhook.Server {
	return nil
}
func (m *migrationACLReconcilerMockManager) GetLogger() logr.Logger { return logr.Discard() }
func (m *migrationACLReconcilerMockManager) GetControllerOptions() crconfig.Controller {
	return crconfig.Controller{}
}
func (m *migrationACLReconcilerMockManager) Elected() <-chan struct{} { return nil }
func (m *migrationACLReconcilerMockManager) AddHealthzCheck(string, healthz.Checker) error {
	return nil
}

func (m *migrationACLReconcilerMockManager) AddReadyzCheck(string, healthz.Checker) error {
	return nil
}
func (m *migrationACLReconcilerMockManager) GetHTTPClient() *http.Client { return nil }
func (m *migrationACLReconcilerMockManager) AddMetricsServerExtraHandler(string, http.Handler) error {
	return nil
}
func (m *migrationACLReconcilerMockManager) GetConfig() *rest.Config { return nil }

var _ ctrl.Manager = (*migrationACLReconcilerMockManager)(nil)

func clientObjectKey(namespace, name string) types.NamespacedName {
	return types.NamespacedName{Namespace: namespace, Name: name}
}

func simpleKafkaUserAuthorization(
	acls ...kafkav1beta2.KafkaUserSpecAuthorizationAclsElem,
) *kafkav1beta2.KafkaUserSpecAuthorization {
	return &kafkav1beta2.KafkaUserSpecAuthorization{
		Type: kafkav1beta2.KafkaUserSpecAuthorizationTypeSimple,
		Acls: acls,
	}
}
