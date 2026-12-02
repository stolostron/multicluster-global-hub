package transporter

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	kafkav1beta2 "github.com/RedHatInsights/strimzi-client-go/apis/kafka.strimzi.io/v1beta2"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"open-cluster-management.io/addon-framework/pkg/addonmanager"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/config"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/controllers/transporter/protocol"
	"github.com/stolostron/multicluster-global-hub/pkg/constants"
	"github.com/stolostron/multicluster-global-hub/pkg/transport"
	"github.com/stolostron/multicluster-global-hub/pkg/utils"
)

var errMigrationACLSetup = errors.New("migration ACL controller registration failed")

// Predicate Tests - These test critical watch logic for Kafka-related resources

const (
	testSecretName      = "some-secret"
	strimziClusterLabel = "strimzi.io/cluster"
	strimziKindLabel    = "strimzi.io/kind"
	strimziKindUser     = "KafkaUser"
)

// assertPredicateAllEvents asserts Create, Update, and Delete predicate results for the same expected value.
func assertPredicateAllEvents(t *testing.T, pred predicate.Funcs, obj client.Object, want bool) {
	t.Helper()
	assert.Equal(t, want, pred.Create(event.CreateEvent{Object: obj}),
		"CreateFunc: transport secret %q must match for reconciliation: %v", obj.GetName(), want)
	assert.Equal(t, want, pred.Update(event.UpdateEvent{ObjectNew: obj}),
		"UpdateFunc: transport secret %q must match for reconciliation: %v", obj.GetName(), want)
	assert.Equal(t, want, pred.Delete(event.DeleteEvent{Object: obj}),
		"DeleteFunc: transport secret %q must match for reconciliation: %v", obj.GetName(), want)
}

// TestSecretPredicate covers create/update/delete filters for transport secrets.
func TestSecretPredicate(t *testing.T) {
	tests := []struct {
		name     string
		obj      *corev1.Secret
		wantBool bool
	}{
		{
			name: "transport secret should match",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      constants.GHTransportSecretName,
					Namespace: utils.GetDefaultNamespace(),
				},
			},
			wantBool: true,
		},
		{
			name: "per-hub BYO transport secret should match",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      constants.GHTransportSecretNameForCluster("hub1"),
					Namespace: utils.GetDefaultNamespace(),
				},
			},
			wantBool: true,
		},
		{
			name: "kafka user secret with strimzi labels should match",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka-user-secret",
					Namespace: utils.GetDefaultNamespace(),
					Labels: map[string]string{
						strimziClusterLabel: protocol.KafkaClusterName,
						strimziKindLabel:    strimziKindUser,
					},
				},
			},
			wantBool: true,
		},
		{
			name: "kafka secret with wrong cluster name should not match",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka-user-secret",
					Namespace: utils.GetDefaultNamespace(),
					Labels: map[string]string{
						strimziClusterLabel: "wrong-cluster",
						strimziKindLabel:    strimziKindUser,
					},
				},
			},
			wantBool: false,
		},
		{
			name: "kafka secret with wrong kind should not match",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka-secret",
					Namespace: utils.GetDefaultNamespace(),
					Labels: map[string]string{
						strimziClusterLabel: protocol.KafkaClusterName,
						strimziKindLabel:    "Kafka",
					},
				},
			},
			wantBool: false,
		},
		{
			name: "other secret should not match",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "other-secret",
					Namespace: utils.GetDefaultNamespace(),
				},
			},
			wantBool: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertPredicateAllEvents(t, secretPred, tt.obj, tt.wantBool)
		})
	}
}

// TestSecretCond matches shared and per-hub BYO transport secret names.
func TestSecretCond(t *testing.T) {
	tests := []struct {
		name     string
		obj      *corev1.Secret
		expected bool
	}{
		{
			name: "transport secret name matches",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: constants.GHTransportSecretName,
				},
			},
			expected: true,
		},
		{
			name: "per-hub BYO transport secret name matches",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: constants.GHTransportSecretNameForCluster("hub1"),
				},
			},
			expected: true,
		},
		{
			name: "kafka user secret with both labels matches",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: testSecretName,
					Labels: map[string]string{
						strimziClusterLabel: protocol.KafkaClusterName,
						strimziKindLabel:    strimziKindUser,
					},
				},
			},
			expected: true,
		},
		{
			name: "kafka secret with only cluster label does not match",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: testSecretName,
					Labels: map[string]string{
						strimziClusterLabel: protocol.KafkaClusterName,
					},
				},
			},
			expected: false,
		},
		{
			name: "kafka secret with only kind label does not match",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: testSecretName,
					Labels: map[string]string{
						strimziKindLabel: strimziKindUser,
					},
				},
			},
			expected: false,
		},
		{
			name: "other secret does not match",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: "other-secret",
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := secretCond(tt.obj)
			assert.Equal(t, tt.expected, result,
				"transport secret %q must match for reconciliation: %v", tt.obj.Name, tt.expected)
		})
	}
}

// State Management Tests

func TestTransportReconcilerIsResourceRemoved(t *testing.T) {
	r := &TransportReconciler{}

	// Test with default state (should be true initially)
	originalState := isResourceRemoved
	defer func() {
		isResourceRemoved = originalState
	}()

	// Test when isResourceRemoved is true
	isResourceRemoved = true
	result := r.IsResourceRemoved()
	assert.True(t, result)

	// Test when isResourceRemoved is false
	isResourceRemoved = false
	result = r.IsResourceRemoved()
	assert.False(t, result)
}

func TestStartControllerSingleton(t *testing.T) {
	// Save and restore the singleton so we don't affect other tests.
	original := transportReconciler
	originalMigrationACL := migrationACLControllerStarted
	t.Cleanup(func() {
		transportReconciler = original
		migrationACLControllerStarted = originalMigrationACL
	})

	existing := &TransportReconciler{}
	transportReconciler = existing
	migrationACLControllerStarted = true

	// Second call must return the pre-existing instance without error.
	controller, err := StartController(config.ControllerOption{})
	assert.NoError(t, err, "StartController should succeed when transport singleton is already initialized")
	assert.Equal(t, existing, controller, "StartController should reuse the existing transport controller instance")
}

func TestStartControllerRetriesMigrationACLSetup(t *testing.T) {
	originalTransport := transportReconciler
	originalMigrationACL := migrationACLControllerStarted
	originalSetup := migrationACLReconcilerSetup
	t.Cleanup(func() {
		transportReconciler = originalTransport
		migrationACLControllerStarted = originalMigrationACL
		migrationACLReconcilerSetup = originalSetup
	})

	scheme := runtime.NewScheme()
	if err := migrationv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(ManagedClusterMigration) error = %v", err)
	}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{migrationv1alpha1.GroupVersion})
	mapper.Add(migrationv1alpha1.GroupVersion.WithKind("ManagedClusterMigration"), meta.RESTScopeNamespace)

	transportReconciler = &TransportReconciler{}
	migrationACLControllerStarted = false
	migrationACLReconcilerSetup = func(ctrl.Manager) error { return errMigrationACLSetup }

	mgr := &migrationACLSetupFailManager{
		client:     fake.NewClientBuilder().WithScheme(scheme).Build(),
		scheme:     scheme,
		restMapper: mapper,
	}

	controller, err := StartController(config.ControllerOption{Manager: mgr})
	assert.ErrorIs(t, err, errMigrationACLSetup, "StartController should return migration ACL setup error")
	assert.Nil(t, controller, "StartController should not return a controller when migration ACL setup fails")
	assert.False(
		t,
		migrationACLControllerStarted,
		"migration ACL controller must not be marked started after setup failure",
	)
}

type migrationACLSetupFailManager struct {
	client     client.Client
	scheme     *runtime.Scheme
	restMapper meta.RESTMapper
	addErr     error
}

func (m *migrationACLSetupFailManager) Add(manager.Runnable) error { return m.addErr }
func (m *migrationACLSetupFailManager) GetClient() client.Client   { return m.client }
func (m *migrationACLSetupFailManager) GetScheme() *runtime.Scheme { return m.scheme }
func (m *migrationACLSetupFailManager) GetFieldIndexer() client.FieldIndexer {
	return nil
}
func (m *migrationACLSetupFailManager) GetCache() cache.Cache { return nil }
func (m *migrationACLSetupFailManager) GetEventRecorderFor(string) record.EventRecorder {
	return nil
}
func (m *migrationACLSetupFailManager) GetRESTMapper() meta.RESTMapper { return m.restMapper }
func (m *migrationACLSetupFailManager) GetAPIReader() client.Reader    { return m.client }
func (m *migrationACLSetupFailManager) Start(context.Context) error    { return nil }
func (m *migrationACLSetupFailManager) GetWebhookServer() webhook.Server {
	return nil
}
func (m *migrationACLSetupFailManager) GetLogger() logr.Logger { return logr.Discard() }
func (m *migrationACLSetupFailManager) GetControllerOptions() crconfig.Controller {
	return crconfig.Controller{}
}
func (m *migrationACLSetupFailManager) Elected() <-chan struct{} { return nil }
func (m *migrationACLSetupFailManager) AddHealthzCheck(string, healthz.Checker) error {
	return nil
}

func (m *migrationACLSetupFailManager) AddReadyzCheck(string, healthz.Checker) error {
	return nil
}
func (m *migrationACLSetupFailManager) GetHTTPClient() *http.Client { return nil }
func (m *migrationACLSetupFailManager) AddMetricsServerExtraHandler(string, http.Handler) error {
	return nil
}
func (m *migrationACLSetupFailManager) GetConfig() *rest.Config { return nil }

var _ ctrl.Manager = (*migrationACLSetupFailManager)(nil)

func TestAMigrationACLReconcilerSetupSuccess(t *testing.T) {
	original := migrationACLControllerStarted
	migrationACLControllerStarted = false
	t.Cleanup(func() { migrationACLControllerStarted = original })

	scheme := runtime.NewScheme()
	if err := migrationv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(ManagedClusterMigration) error = %v", err)
	}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{migrationv1alpha1.GroupVersion})
	mapper.Add(migrationv1alpha1.GroupVersion.WithKind("ManagedClusterMigration"), meta.RESTScopeNamespace)

	mgr := &migrationACLSetupFailManager{
		client:     fake.NewClientBuilder().WithScheme(scheme).Build(),
		scheme:     scheme,
		restMapper: mapper,
	}

	if err := setupMigrationACLReconciler(mgr); err != nil {
		t.Fatalf("setupMigrationACLReconciler() error = %v", err)
	}
	if !migrationACLControllerStarted {
		t.Fatal("expected migration ACL controller to be marked started")
	}
}

func TestSyncManagerTransportConnAndPersist(t *testing.T) {
	ctx := context.Background()
	ns := utils.GetDefaultNamespace()
	scheme := runtime.NewScheme()
	if err := v1alpha4.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(MulticlusterGlobalHub) error = %v", err)
	}

	mgh := &v1alpha4.MulticlusterGlobalHub{
		ObjectMeta: metav1.ObjectMeta{Name: "globalhub", Namespace: ns},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(mgh).
		WithStatusSubresource(&v1alpha4.MulticlusterGlobalHub{}).
		Build()
	config.SetMGHNamespacedName(types.NamespacedName{Name: mgh.Name, Namespace: mgh.Namespace})
	t.Cleanup(func() {
		config.SetMGHNamespacedName(types.NamespacedName{})
		config.SetTransporterConn(nil)
	})

	mgr := &migrationACLSetupFailManager{
		client: fakeClient,
		scheme: scheme,
	}
	reconciler := &TransportReconciler{
		Manager:     mgr,
		transporter: &noopTransporter{},
	}

	result, err := reconciler.syncManagerTransportConnAndPersist(ctx)
	assert.NoError(t, err)
	assert.Equal(t, time.Duration(0), result.RequeueAfter)

	updatedMGH := &v1alpha4.MulticlusterGlobalHub{}
	err = fakeClient.Get(ctx, types.NamespacedName{Name: mgh.Name, Namespace: mgh.Namespace}, updatedMGH)
	assert.NoError(t, err)
	assert.Contains(t, updatedMGH.Status.Components, config.COMPONENTS_KAFKA_NAME)
}

func TestSyncManagerTransportConnAndPersistRequeue(t *testing.T) {
	ctx := context.Background()
	ns := utils.GetDefaultNamespace()
	scheme := runtime.NewScheme()
	if err := v1alpha4.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(MulticlusterGlobalHub) error = %v", err)
	}
	if err := kafkav1beta2.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(Kafka) error = %v", err)
	}

	mgh := &v1alpha4.MulticlusterGlobalHub{
		ObjectMeta: metav1.ObjectMeta{Name: "globalhub", Namespace: ns},
	}
	notReadyType := "Ready"
	notReadyStatus := "False"
	notReadyReason := "NotReady"
	notReadyMessage := "Kafka cluster not ready"
	notReadyKafka := &kafkav1beta2.Kafka{
		ObjectMeta: metav1.ObjectMeta{Name: protocol.KafkaClusterName, Namespace: ns},
		Spec: &kafkav1beta2.KafkaSpec{
			Kafka: kafkav1beta2.KafkaSpecKafka{
				Listeners: []kafkav1beta2.KafkaSpecKafkaListenersElem{
					{Name: "tls", Port: 9093, Type: "nodeport", Tls: true},
				},
			},
		},
		Status: &kafkav1beta2.KafkaStatus{
			Conditions: []kafkav1beta2.KafkaStatusConditionsElem{
				{
					Type:    &notReadyType,
					Status:  &notReadyStatus,
					Reason:  &notReadyReason,
					Message: &notReadyMessage,
				},
			},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mgh, notReadyKafka).Build()
	config.SetMGHNamespacedName(types.NamespacedName{Name: mgh.Name, Namespace: mgh.Namespace})
	t.Cleanup(func() {
		config.SetMGHNamespacedName(types.NamespacedName{})
		config.SetTransporter(nil)
		config.SetTransporterConn(nil)
	})

	mgr := &migrationACLSetupFailManager{client: fakeClient, scheme: scheme}
	reconciler := &TransportReconciler{
		Manager:     mgr,
		transporter: protocol.NewStrimziTransporter(mgr, mgh, protocol.WithContext(ctx)),
	}

	result, err := reconciler.syncManagerTransportConnAndPersist(ctx)
	assert.NoError(t, err)
	assert.Equal(t, 5*time.Second, result.RequeueAfter)
}

func TestSyncManagerTransportConnAndPersistError(t *testing.T) {
	ctx := context.Background()
	ns := utils.GetDefaultNamespace()
	scheme := runtime.NewScheme()
	if err := v1alpha4.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(MulticlusterGlobalHub) error = %v", err)
	}
	if err := kafkav1beta2.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(Kafka) error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme(corev1) error = %v", err)
	}

	mgh := &v1alpha4.MulticlusterGlobalHub{
		ObjectMeta: metav1.ObjectMeta{Name: "globalhub", Namespace: ns},
	}
	readyType := "Ready"
	readyStatus := "True"
	bootServer := "kafka-kafka-bootstrap.example.svc:9092"
	clusterID := "test-cluster-id"
	readyKafka := &kafkav1beta2.Kafka{
		ObjectMeta: metav1.ObjectMeta{Name: protocol.KafkaClusterName, Namespace: ns},
		Spec: &kafkav1beta2.KafkaSpec{
			Kafka: kafkav1beta2.KafkaSpecKafka{
				Listeners: []kafkav1beta2.KafkaSpecKafkaListenersElem{
					{Name: "tls", Port: 9093, Type: "nodeport", Tls: true},
				},
			},
		},
		Status: &kafkav1beta2.KafkaStatus{
			ClusterId: &clusterID,
			Listeners: []kafkav1beta2.KafkaStatusListenersElem{
				{BootstrapServers: &bootServer, Certificates: []string{"cert"}},
			},
			Conditions: []kafkav1beta2.KafkaStatusConditionsElem{
				{Type: &readyType, Status: &readyStatus},
			},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mgh, readyKafka).Build()
	config.SetMGHNamespacedName(types.NamespacedName{Name: mgh.Name, Namespace: mgh.Namespace})
	t.Cleanup(func() {
		config.SetMGHNamespacedName(types.NamespacedName{})
		config.SetTransporter(nil)
		config.SetTransporterConn(nil)
	})

	mgr := &migrationACLSetupFailManager{client: fakeClient, scheme: scheme}
	reconciler := &TransportReconciler{
		Manager:     mgr,
		transporter: protocol.NewStrimziTransporter(mgr, mgh, protocol.WithContext(ctx)),
	}

	_, err := reconciler.syncManagerTransportConnAndPersist(ctx)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get manager transport connection")
}

type noopTransporter struct{}

func (n *noopTransporter) EnsureUser(clusterName string) (string, error) { return "", nil }
func (n *noopTransporter) EnsureTopic(clusterName string) (*transport.ClusterTopic, error) {
	return nil, nil
}

func (n *noopTransporter) GetConnCredential(clusterName string) (*transport.KafkaConfig, error) {
	return nil, nil
}
func (n *noopTransporter) EnsureKafka() (bool, error)     { return false, nil }
func (n *noopTransporter) Prune(clusterName string) error { return nil }

type triggerCall struct {
	clusterName string
	addonName   string
}

type fakeAddonManager struct {
	addonmanager.AddonManager
	triggers []triggerCall
}

func (f *fakeAddonManager) Trigger(clusterName, addonName string) {
	f.triggers = append(f.triggers, triggerCall{
		clusterName: clusterName,
		addonName:   addonName,
	})
}

func newBYOKafkaStatus(initialTransition metav1.Time) v1alpha4.StatusCondition {
	return v1alpha4.StatusCondition{
		Kind:               "TransportConnection",
		Name:               config.COMPONENTS_KAFKA_NAME,
		Type:               config.COMPONENTS_AVAILABLE,
		Status:             config.CONDITION_STATUS_TRUE,
		Reason:             "TransportConnectionSet",
		Message:            "Use customized transport, connection has set using provided secret",
		LastTransitionTime: initialTransition,
	}
}

func setupBYOTransportReconcilerTest(
	t *testing.T,
	mghKey types.NamespacedName,
	initialTransition metav1.Time,
	extraObjs ...client.Object,
) (*TransportReconciler, client.Client, *fakeAddonManager) {
	t.Helper()
	origMGHKey := config.GetMGHNamespacedName()
	origConn := config.GetTransporterConn()
	origTransporter := config.GetTransporter()
	origBYO := config.IsBYOKafka()
	origACMReady := config.IsACMResourceReady()
	origAddonMgr := config.GetAddonManager()
	t.Cleanup(func() {
		config.SetMGHNamespacedName(origMGHKey)
		config.SetTransporterConn(origConn)
		config.SetTransporter(origTransporter)
		config.SetBYOKafka(origBYO)
		config.SetACMResourceReady(origACMReady)
		config.SetAddonManager(origAddonMgr)
	})

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme), "corev1 scheme registration must succeed")
	require.NoError(t, v1alpha4.AddToScheme(scheme), "v1alpha4 scheme registration must succeed")

	mgh := &v1alpha4.MulticlusterGlobalHub{
		ObjectMeta: metav1.ObjectMeta{
			Name:      mghKey.Name,
			Namespace: mghKey.Namespace,
		},
		Spec: v1alpha4.MulticlusterGlobalHubSpec{
			DataLayerSpec: v1alpha4.DataLayerSpec{
				Kafka: v1alpha4.KafkaSpec{
					KafkaTopics: v1alpha4.KafkaTopics{
						SpecTopic:   "gh-spec",
						StatusTopic: "gh-status",
					},
				},
			},
		},
		Status: v1alpha4.MulticlusterGlobalHubStatus{
			Components: map[string]v1alpha4.StatusCondition{
				config.COMPONENTS_KAFKA_NAME: newBYOKafkaStatus(initialTransition),
			},
		},
	}

	sharedSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      constants.GHTransportSecretName,
			Namespace: mghKey.Namespace,
		},
		Data: map[string][]byte{
			"bootstrap_server": []byte("kafka.example.com:9093"),
			"ca.crt":           []byte("shared-ca"),
			"client.crt":       []byte("shared-cert"),
			"client.key":       []byte("shared-key"),
		},
	}

	objs := append([]client.Object{mgh, sharedSecret}, extraObjs...)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha4.MulticlusterGlobalHub{}).
		WithObjects(objs...).
		Build()

	config.SetMGHNamespacedName(mghKey)
	config.SetTransporterConn(nil)
	config.SetACMResourceReady(true)
	spyAddonMgr := &fakeAddonManager{}
	config.SetAddonManager(spyAddonMgr)

	r := NewTransportReconciler(&migrationACLSetupFailManager{
		client: fakeClient,
		scheme: scheme,
	})
	ctx := context.Background()

	// Seed the cached shared connection via an initial MGH reconcile.
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: mghKey})
	require.NoError(t, err, "initial MGH reconcile must succeed")
	assert.Empty(t, spyAddonMgr.triggers, "initial MGH reconcile must not directly trigger a per-hub addon")

	resetBYOKafkaStatus(t, ctx, fakeClient, mghKey, initialTransition)
	spyAddonMgr.triggers = nil
	return r, fakeClient, spyAddonMgr
}

func resetBYOKafkaStatus(
	t *testing.T,
	ctx context.Context,
	c client.Client,
	mghKey types.NamespacedName,
	initialTransition metav1.Time,
) {
	t.Helper()
	cur := &v1alpha4.MulticlusterGlobalHub{}
	require.NoError(t, c.Get(ctx, mghKey, cur), "fetching MGH to reset kafka status must succeed")
	cur.Status.Components[config.COMPONENTS_KAFKA_NAME] = newBYOKafkaStatus(initialTransition)
	require.NoError(t, c.Status().Update(ctx, cur), "resetting MGH kafka component status must succeed")
}

func secretReqForTest(t *testing.T, ctx context.Context, namespace, name string) ctrl.Request {
	t.Helper()
	reqs := secretRequestMapper(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
	})
	require.Len(t, reqs, 1, "secretRequestMapper must emit exactly one tagged reconcile request")
	return reqs[0]
}

// TestReconcileBYOPerHubSecretTriggersAddonAndMGHStatus verifies that a per-hub BYO Kafka transport
// secret event in the MGH namespace forces an MGH kafka component status update and triggers the
// addon for that hub, so the spoke transport-config ManifestWork is re-rendered (ACM-52054).
func TestReconcileBYOPerHubSecretTriggersAddonAndMGHStatus(t *testing.T) {
	const ns = "multicluster-global-hub"
	mghKey := types.NamespacedName{Namespace: ns, Name: "multiclusterglobalhub"}
	initialTransition := metav1.NewTime(time.Now().Add(-5 * time.Minute).Truncate(time.Second))
	r, fakeClient, spyAddonMgr := setupBYOTransportReconcilerTest(t, mghKey, initialTransition)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, secretReqForTest(t, ctx, ns, constants.GHTransportSecretNameForCluster("hub1")))
	require.NoError(t, err, "reconciling per-hub BYO secret event in MGH namespace must succeed")

	cur := &v1alpha4.MulticlusterGlobalHub{}
	require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching MGH after per-hub secret reconcile must succeed")
	assert.True(t, cur.Status.Components[config.COMPONENTS_KAFKA_NAME].LastTransitionTime.After(initialTransition.Time),
		"per-hub BYO secret event must advance MGH kafka component LastTransitionTime")
	assert.Equal(t, []triggerCall{{
		clusterName: "hub1",
		addonName:   constants.GHClusterManagementAddonName,
	}}, spyAddonMgr.triggers, "per-hub BYO secret event must trigger that hub's addon")
}

// TestReconcileBYOPerHubSecretUnrelatedNamespaceIgnored verifies that a per-hub secret in an
// unrelated namespace does not bump MGH status or trigger any addon.
func TestReconcileBYOPerHubSecretUnrelatedNamespaceIgnored(t *testing.T) {
	const ns = "multicluster-global-hub"
	mghKey := types.NamespacedName{Namespace: ns, Name: "multiclusterglobalhub"}
	initialTransition := metav1.NewTime(time.Now().Add(-5 * time.Minute).Truncate(time.Second))
	r, fakeClient, spyAddonMgr := setupBYOTransportReconcilerTest(t, mghKey, initialTransition)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, secretReqForTest(t, ctx, "other-namespace", constants.GHTransportSecretNameForCluster("hub1")))
	require.NoError(t, err, "reconciling per-hub secret event in unrelated namespace must succeed")

	cur := &v1alpha4.MulticlusterGlobalHub{}
	require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching MGH after unrelated-namespace secret event must succeed")
	assert.Equal(t, initialTransition.Time, cur.Status.Components[config.COMPONENTS_KAFKA_NAME].LastTransitionTime.Time,
		"per-hub secret in another namespace must not bump MGH status")
	assert.Empty(t, spyAddonMgr.triggers, "per-hub secret in another namespace must not trigger any addon")
}

// TestReconcileBYOPerHubSecretNoLoopFollowUp verifies that follow-up MGH reconciles (steady-state
// and after a per-hub secret status update) short-circuit without bumping status or triggering addons.
func TestReconcileBYOPerHubSecretNoLoopFollowUp(t *testing.T) {
	const ns = "multicluster-global-hub"
	mghKey := types.NamespacedName{Namespace: ns, Name: "multiclusterglobalhub"}
	initialTransition := metav1.NewTime(time.Now().Add(-5 * time.Minute).Truncate(time.Second))
	r, fakeClient, spyAddonMgr := setupBYOTransportReconcilerTest(t, mghKey, initialTransition)
	ctx := context.Background()

	// Steady-state MGH reconcile with unchanged shared secret must not bump status.
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: mghKey})
	require.NoError(t, err, "steady-state MGH reconcile must succeed")

	cur := &v1alpha4.MulticlusterGlobalHub{}
	require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching MGH after steady-state reconcile must succeed")
	assert.Equal(t, initialTransition.Time, cur.Status.Components[config.COMPONENTS_KAFKA_NAME].LastTransitionTime.Time,
		"MGH reconcile with unchanged shared secret must not bump LastTransitionTime")
	assert.Empty(t, spyAddonMgr.triggers, "steady-state MGH reconcile must not trigger any addon")

	// Trigger a per-hub secret update, then confirm the follow-up MGH reconcile short-circuits.
	_, err = r.Reconcile(ctx, secretReqForTest(t, ctx, ns, constants.GHTransportSecretNameForCluster("hub1")))
	require.NoError(t, err, "per-hub secret reconcile before follow-up check must succeed")
	require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching MGH after per-hub secret reconcile must succeed")
	afterPerHubTransition := cur.Status.Components[config.COMPONENTS_KAFKA_NAME].LastTransitionTime
	spyAddonMgr.triggers = nil

	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: mghKey})
	require.NoError(t, err, "follow-up MGH reconcile after per-hub status update must succeed")
	require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching MGH after follow-up reconcile must succeed")
	assert.Equal(t, afterPerHubTransition.Time, cur.Status.Components[config.COMPONENTS_KAFKA_NAME].LastTransitionTime.Time,
		"follow-up MGH reconcile must not re-update status")
	assert.Empty(t, spyAddonMgr.triggers, "follow-up MGH reconcile must not trigger any addon")
}

// TestReconcileBYOPerHubSecretNilAddonManager verifies that a per-hub secret event before the
// addon manager starts does not panic and still advances MGH status.
func TestReconcileBYOPerHubSecretNilAddonManager(t *testing.T) {
	const ns = "multicluster-global-hub"
	mghKey := types.NamespacedName{Namespace: ns, Name: "multiclusterglobalhub"}
	initialTransition := metav1.NewTime(time.Now().Add(-5 * time.Minute).Truncate(time.Second))
	r, fakeClient, _ := setupBYOTransportReconcilerTest(t, mghKey, initialTransition)
	ctx := context.Background()

	config.SetAddonManager(nil)
	_, err := r.Reconcile(ctx, secretReqForTest(t, ctx, ns, constants.GHTransportSecretNameForCluster("hub2")))
	require.NoError(t, err, "reconciling per-hub secret event with nil addonManager must succeed")

	cur := &v1alpha4.MulticlusterGlobalHub{}
	require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching MGH after nil-addonManager reconcile must succeed")
	assert.True(t, cur.Status.Components[config.COMPONENTS_KAFKA_NAME].LastTransitionTime.After(initialTransition.Time),
		"per-hub BYO secret event with nil addonManager must still advance MGH status")
}

// TestReconcileBYOSharedSecretRotation verifies that shared BYO secret rotation advances MGH status
// via updateConn without issuing a direct per-hub addon trigger.
func TestReconcileBYOSharedSecretRotation(t *testing.T) {
	const ns = "multicluster-global-hub"
	mghKey := types.NamespacedName{Namespace: ns, Name: "multiclusterglobalhub"}
	initialTransition := metav1.NewTime(time.Now().Add(-5 * time.Minute).Truncate(time.Second))
	r, fakeClient, spyAddonMgr := setupBYOTransportReconcilerTest(t, mghKey, initialTransition)
	ctx := context.Background()

	updatedShared := &corev1.Secret{}
	sharedKey := types.NamespacedName{Namespace: ns, Name: constants.GHTransportSecretName}
	require.NoError(t, fakeClient.Get(ctx, sharedKey, updatedShared), "fetching shared BYO secret must succeed")
	updatedShared.Data["client.crt"] = []byte("rotated-shared-cert")
	require.NoError(t, fakeClient.Update(ctx, updatedShared), "updating shared BYO secret must succeed")

	_, err := r.Reconcile(ctx, secretReqForTest(t, ctx, ns, constants.GHTransportSecretName))
	require.NoError(t, err, "reconciling shared BYO secret rotation must succeed")

	cur := &v1alpha4.MulticlusterGlobalHub{}
	require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching MGH after shared BYO secret rotation must succeed")
	assert.True(t, cur.Status.Components[config.COMPONENTS_KAFKA_NAME].LastTransitionTime.After(initialTransition.Time),
		"shared BYO secret content change must advance MGH status")
	assert.Empty(t, spyAddonMgr.triggers, "shared BYO secret change relies on MetaController fanout")
}

// TestReconcileMGHNamedLikeTransportSecretIsNotTreatedAsPerHubEvent guards against parsing an MGH
// event name as a per-hub transport secret name (CodeRabbit review on #3015). Requests carry only
// namespace/name, so an MGH whose own name looks like a per-hub secret must not force a status
// update or an addon Trigger - that would loop, because MGHPred admits every update.
func TestReconcileMGHNamedLikeTransportSecretIsNotTreatedAsPerHubEvent(t *testing.T) {
	origMGHKey := config.GetMGHNamespacedName()
	origConn := config.GetTransporterConn()
	origTransporter := config.GetTransporter()
	origBYO := config.IsBYOKafka()
	origACMReady := config.IsACMResourceReady()
	origAddonMgr := config.GetAddonManager()
	t.Cleanup(func() {
		config.SetMGHNamespacedName(origMGHKey)
		config.SetTransporterConn(origConn)
		config.SetTransporter(origTransporter)
		config.SetBYOKafka(origBYO)
		config.SetACMResourceReady(origACMReady)
		config.SetAddonManager(origAddonMgr)
	})

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme), "corev1 scheme registration must succeed")
	require.NoError(t, v1alpha4.AddToScheme(scheme), "v1alpha4 scheme registration must succeed")

	const ns = "multicluster-global-hub"
	// An MGH whose name collides with a per-hub BYO transport secret name.
	mghKey := types.NamespacedName{Namespace: ns, Name: constants.GHTransportSecretNameForCluster("hub1")}
	initialTransition := metav1.NewTime(time.Now().Add(-5 * time.Minute).Truncate(time.Second))

	mgh := &v1alpha4.MulticlusterGlobalHub{
		ObjectMeta: metav1.ObjectMeta{
			Name:      mghKey.Name,
			Namespace: mghKey.Namespace,
		},
		Spec: v1alpha4.MulticlusterGlobalHubSpec{
			DataLayerSpec: v1alpha4.DataLayerSpec{
				Kafka: v1alpha4.KafkaSpec{
					KafkaTopics: v1alpha4.KafkaTopics{
						SpecTopic:   "gh-spec",
						StatusTopic: "gh-status",
					},
				},
			},
		},
		Status: v1alpha4.MulticlusterGlobalHubStatus{
			Components: map[string]v1alpha4.StatusCondition{
				config.COMPONENTS_KAFKA_NAME: {
					Kind:               "TransportConnection",
					Name:               config.COMPONENTS_KAFKA_NAME,
					Type:               config.COMPONENTS_AVAILABLE,
					Status:             config.CONDITION_STATUS_TRUE,
					Reason:             "TransportConnectionSet",
					Message:            "Use customized transport, connection has set using provided secret",
					LastTransitionTime: initialTransition,
				},
			},
		},
	}

	sharedSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      constants.GHTransportSecretName,
			Namespace: ns,
		},
		Data: map[string][]byte{
			"bootstrap_server": []byte("kafka.example.com:9093"),
			"ca.crt":           []byte("shared-ca"),
			"client.crt":       []byte("shared-cert"),
			"client.key":       []byte("shared-key"),
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha4.MulticlusterGlobalHub{}).
		WithObjects(mgh, sharedSecret).
		Build()

	config.SetMGHNamespacedName(mghKey)
	config.SetTransporterConn(nil)
	config.SetACMResourceReady(true)
	spyAddonMgr := &fakeAddonManager{}
	config.SetAddonManager(spyAddonMgr)

	r := NewTransportReconciler(&migrationACLSetupFailManager{client: fakeClient, scheme: scheme})
	ctx := context.Background()

	// First reconcile seeds the shared connection; second is the steady-state MGH reconcile.
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: mghKey})
	require.NoError(t, err, "initial reconcile of colliding-name MGH must succeed")

	cur := &v1alpha4.MulticlusterGlobalHub{}
	require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching colliding-name MGH after initial reconcile must succeed")
	cur.Status.Components[config.COMPONENTS_KAFKA_NAME] = v1alpha4.StatusCondition{
		Kind:               "TransportConnection",
		Name:               config.COMPONENTS_KAFKA_NAME,
		Type:               config.COMPONENTS_AVAILABLE,
		Status:             config.CONDITION_STATUS_TRUE,
		Reason:             "TransportConnectionSet",
		Message:            "Use customized transport, connection has set using provided secret",
		LastTransitionTime: initialTransition,
	}
	require.NoError(t, fakeClient.Status().Update(ctx, cur), "resetting colliding-name MGH kafka status must succeed")
	spyAddonMgr.triggers = nil

	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: mghKey})
	require.NoError(t, err, "steady-state reconcile of colliding-name MGH must succeed")
	require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching colliding-name MGH after steady-state reconcile must succeed")
	assert.Equal(t, initialTransition.Time, cur.Status.Components[config.COMPONENTS_KAFKA_NAME].LastTransitionTime.Time,
		"MGH event whose name looks like a per-hub secret must not force a status update")
	assert.Empty(t, spyAddonMgr.triggers,
		"MGH event whose name looks like a per-hub secret must not trigger a per-hub addon")

	// A per-hub Secret that carries exactly the MGH's name must still be handled as a Secret event
	// through secretRequestMapper (Create/Update), while a follow-up MGH reconcile while that
	// colliding Secret exists must NOT trigger a loop, and deleting the colliding Secret must still
	// trigger the per-hub reconcile so the spoke falls back to the shared secret.
	collidingSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      mghKey.Name,
			Namespace: ns,
		},
		Data: map[string][]byte{
			"bootstrap_server": []byte("per-hub.example.com:9093"),
			"ca.crt":           []byte("per-hub-ca"),
			"client.crt":       []byte("per-hub-cert"),
			"client.key":       []byte("per-hub-key"),
		},
	}
	require.NoError(t, fakeClient.Create(ctx, collidingSecret), "creating colliding per-hub Secret must succeed")
	collidingReqs := secretRequestMapper(ctx, collidingSecret)
	require.Len(t, collidingReqs, 1, "secretRequestMapper must emit one request for colliding per-hub Secret")

	resetKafkaStatus := func() {
		require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching MGH before status reset must succeed")
		cur.Status.Components[config.COMPONENTS_KAFKA_NAME] = v1alpha4.StatusCondition{
			Kind:               "TransportConnection",
			Name:               config.COMPONENTS_KAFKA_NAME,
			Type:               config.COMPONENTS_AVAILABLE,
			Status:             config.CONDITION_STATUS_TRUE,
			Reason:             "TransportConnectionSet",
			Message:            "Use customized transport, connection has set using provided secret",
			LastTransitionTime: initialTransition,
		}
		require.NoError(t, fakeClient.Status().Update(ctx, cur), "updating MGH kafka status during reset must succeed")
		spyAddonMgr.triggers = nil
	}

	// 1. Secret Create/Update event for the colliding Secret triggers the hub's addon and bumps status.
	resetKafkaStatus()
	_, err = r.Reconcile(ctx, collidingReqs[0])
	require.NoError(t, err, "reconciling colliding per-hub Secret create/update event must succeed")
	require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching MGH after colliding Secret create/update must succeed")
	assert.True(t, cur.Status.Components[config.COMPONENTS_KAFKA_NAME].LastTransitionTime.After(initialTransition.Time),
		"colliding per-hub Secret event must advance MGH status")
	assert.Equal(t, []triggerCall{{
		clusterName: "hub1",
		addonName:   constants.GHClusterManagementAddonName,
	}}, spyAddonMgr.triggers,
		"a per-hub Secret sharing the MGH name must still trigger that hub's addon")

	// 2. Follow-up MGH reconcile while the colliding Secret STILL exists must NOT loop or trigger.
	afterCreateTransition := cur.Status.Components[config.COMPONENTS_KAFKA_NAME].LastTransitionTime
	spyAddonMgr.triggers = nil
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: mghKey})
	require.NoError(t, err, "follow-up MGH reconcile while colliding Secret exists must succeed")
	require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching MGH after follow-up reconcile with colliding Secret must succeed")
	assert.Equal(
		t,
		afterCreateTransition.Time,
		cur.Status.Components[config.COMPONENTS_KAFKA_NAME].LastTransitionTime.Time,
		"follow-up MGH reconcile while colliding Secret exists must not force a status update",
	)
	assert.Empty(t, spyAddonMgr.triggers,
		"follow-up MGH reconcile while colliding Secret exists must not trigger the addon")

	// 3. Deleting the colliding Secret (now absent from the API server) must still trigger fallback.
	require.NoError(t, fakeClient.Delete(ctx, collidingSecret), "deleting colliding per-hub Secret must succeed")
	resetKafkaStatus()
	_, err = r.Reconcile(ctx, collidingReqs[0])
	require.NoError(t, err, "reconciling colliding per-hub Secret delete event must succeed")
	require.NoError(t, fakeClient.Get(ctx, mghKey, cur), "fetching MGH after colliding Secret delete must succeed")
	assert.True(t, cur.Status.Components[config.COMPONENTS_KAFKA_NAME].LastTransitionTime.After(initialTransition.Time),
		"deleting a colliding per-hub Secret must still advance MGH status")
	assert.Equal(t, []triggerCall{{
		clusterName: "hub1",
		addonName:   constants.GHClusterManagementAddonName,
	}}, spyAddonMgr.triggers,
		"deleting a colliding per-hub Secret must still trigger fallback to the shared secret")

	assert.Nil(t, secretRequestMapper(ctx, nil), "secretRequestMapper must return nil for a nil object")
}
