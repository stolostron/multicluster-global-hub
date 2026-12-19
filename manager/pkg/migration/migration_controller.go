// Copyright (c) 2025 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package migration

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	cecontext "github.com/cloudevents/sdk-go/v2/context"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	"open-cluster-management.io/managed-serviceaccount/apis/authentication/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/stolostron/multicluster-global-hub/manager/pkg/configs"
	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	migrationbundle "github.com/stolostron/multicluster-global-hub/pkg/bundle/migration"
	"github.com/stolostron/multicluster-global-hub/pkg/constants"
	"github.com/stolostron/multicluster-global-hub/pkg/logger"
	"github.com/stolostron/multicluster-global-hub/pkg/transport"
	"github.com/stolostron/multicluster-global-hub/pkg/utils"
)

const (
	klusterletConfigNamePrefix = "migration-"
	bootstrapSecretNamePrefix  = "bootstrap-"
)

var (
	// the following timeouts are accumulated from the start of the migration
	migratingTimeout   time.Duration = 5 * time.Minute
	cleaningTimeout    time.Duration = 5 * time.Minute
	rollbackingTimeout time.Duration = 12 * time.Minute
	registeringTimeout time.Duration = 12 * time.Minute
)

const RETRY_TIMES = 3

var log = logger.DefaultZapLogger()

// ClusterMigrationController reconciles a ManagedClusterMigration object
type ClusterMigrationController struct {
	client.Client
	transport.Producer
	EventRecorder  record.EventRecorder
	Scheme         *runtime.Scheme
	migrationTopic string
}

var migrationCtrl *ClusterMigrationController

func AddMigrationToManager(mgr ctrl.Manager, producer transport.Producer, managerConfig *configs.ManagerConfig) error {
	if migrationCtrl != nil {
		return nil
	}

	var migrationTopic string
	if managerConfig.TransportConfig != nil && managerConfig.TransportConfig.KafkaCredential != nil {
		migrationTopic = managerConfig.TransportConfig.KafkaCredential.GetMigrationTopic()
	}

	migrationController := &ClusterMigrationController{
		Client:         mgr.GetClient(),
		Producer:       producer,
		EventRecorder:  mgr.GetEventRecorderFor("migration-event-recorder"),
		Scheme:         mgr.GetScheme(),
		migrationTopic: migrationTopic,
	}

	err := migrationController.SetupWithManager(mgr)
	if err != nil {
		return err
	}
	migrationCtrl = migrationController
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (m *ClusterMigrationController) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("migration-ctrl").
		// Only migrations in the global hub namespace are processed. OLM aggregates create rights on
		// ManagedClusterMigration into the default admin/edit roles, so a namespace tenant can create
		// one anywhere; those must not trigger reconciles (CVE-2026-133354).
		For(&migrationv1alpha1.ManagedClusterMigration{},
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetNamespace() == utils.GetDefaultNamespace()
			}))).
		Watches(&v1beta1.ManagedServiceAccount{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				return []reconcile.Request{
					{
						NamespacedName: types.NamespacedName{
							Name:      obj.GetName(), // the msa name = migration name
							Namespace: utils.GetDefaultNamespace(),
						},
					},
				}
			}),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc: func(e event.CreateEvent) bool {
					return false
				},
				UpdateFunc: func(e event.UpdateEvent) bool {
					return false
				},
				DeleteFunc: func(e event.DeleteEvent) bool {
					e.Object.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
					labels := e.Object.GetLabels()
					if value, ok := labels["owner"]; ok {
						if value == strings.ToLower(constants.ManagedClusterMigrationKind) {
							return !e.DeleteStateUnknown
						}
						return false
					}
					return false
				},
			})).
		Watches(&corev1.Secret{}, &handler.EnqueueRequestForObject{},
			builder.WithPredicates(predicate.Funcs{
				CreateFunc: func(e event.CreateEvent) bool {
					return e.Object.GetLabels()[constants.LabelKeyIsManagedServiceAccount] == "true"
				},
				UpdateFunc: func(e event.UpdateEvent) bool {
					if e.ObjectNew.GetLabels()[constants.LabelKeyIsManagedServiceAccount] == "true" {
						return e.ObjectOld.GetResourceVersion() != e.ObjectNew.GetResourceVersion()
					}
					return false
				},
				DeleteFunc: func(e event.DeleteEvent) bool {
					// case 1: the secret is deleted by user. In this case, the secret will be created by managedserviceaccount
					// so we do not need to handle it in deleteFunc. instead, we handle it in createFunc.
					// case 2: the secret is deleted by managedserviceaccount. we will handle it in managedserviceaccount deleteFunc.
					return false
				},
			})).
		Complete(m)
}

func (m *ClusterMigrationController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log.Debugf("reconcile managed cluster migration %v", req)

	// get the current migration - prioritize normal migrations first
	mcm, err := m.selectAndPrepareMigration(ctx, req)
	if err != nil {
		log.Errorf("failed to get managedclustermigration %v", err)
		return ctrl.Result{}, err
	}

	// If no active migration found, check if a failed migration needs rollback retry
	if mcm == nil {
		requeue, err := m.handleRollbackRetryRequest(ctx, req)
		if err != nil {
			log.Errorf("failed to handle rollback retry request: %v", err)
			return ctrl.Result{}, err
		}
		if requeue {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		return ctrl.Result{}, nil
	}

	AddMigrationStatus(string(mcm.GetUID()))
	defer func() {
		if mcm.Status.Phase == migrationv1alpha1.PhaseCompleted || mcm.Status.Phase == migrationv1alpha1.PhaseFailed {
			RemoveMigrationStatus(string(mcm.GetUID()))
		}
	}()

	if mcm.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}

	// setup custom timeouts from config
	if err := m.SetupMigrationStageTimeout(mcm); err != nil {
		log.Errorf("failed to setup timeouts from config: %v", err)
		return ctrl.Result{}, err
	}

	// validating
	requeue, err := m.validating(ctx, mcm)
	if err != nil {
		return ctrl.Result{}, err
	}
	if requeue {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// After validating, the cluster list is set in the memory cache(by migration status handler).
	// while it may be lost after manager restart, we need to set the cluster list into the memory cache again.
	if err := m.RestoreClusterList(ctx, mcm); err != nil {
		log.Errorf("failed to set clusterList %v", err)
		return ctrl.Result{}, err
	}

	// initializing
	requeue, err = m.initializing(ctx, mcm)
	if err != nil {
		return ctrl.Result{}, err
	}
	if requeue {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// deploying
	requeue, err = m.deploying(ctx, mcm)
	if err != nil {
		return ctrl.Result{}, err
	}
	if requeue {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// registering
	requeue, err = m.registering(ctx, mcm)
	if err != nil {
		return ctrl.Result{}, err
	}
	if requeue {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// rollbacking
	requeue, err = m.rollbacking(ctx, mcm)
	if err != nil {
		return ctrl.Result{}, err
	}
	if requeue {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// cleaning
	requeue, err = m.cleaning(ctx, mcm)
	if err != nil {
		return ctrl.Result{}, err
	}
	if requeue {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	return ctrl.Result{}, nil
}

// sendEventToTargetHub:
// 1. only send the msa info to allow auto approve if KlusterletAddonConfig is nil -> registering
// 2. if KlusterletAddonConfig is not nil -> deploying
func (m *ClusterMigrationController) sendEventToTargetHub(ctx context.Context,
	migration *migrationv1alpha1.ManagedClusterMigration, stage string, managedClusters []string,
	rollbackStage string,
) error {
	// if the target cluster is local cluster, then the msaNamespace is open-cluster-management-agent-addon
	isLocalCluster := false
	managedCluster := &clusterv1.ManagedCluster{}
	if err := m.Get(ctx, types.NamespacedName{
		Name: migration.Spec.To,
	}, managedCluster); err != nil {
		return err
	}
	if managedCluster.Labels[constants.LocalClusterName] == "true" {
		isLocalCluster = true
	}
	log.Debugf("%s is %v", migration.Spec.To, isLocalCluster)

	managedClusterMigrationToEvent := &migrationbundle.MigrationTargetBundle{
		MigrationId:               string(migration.GetUID()),
		Stage:                     stage,
		FromHub:                   migration.Spec.From,
		ManagedClusters:           managedClusters,
		RollbackStage:             rollbackStage,
		ManagedServiceAccountName: migration.Name,
		// the timeout in agent part should less than manager part,
		// the event in agent need time to send event to manager
		RegisteringTimeoutMinutes: int((registeringTimeout - 2*time.Minute).Minutes()),
	}

	// namespace
	installNamespace, err := m.getManagedServiceAccountAddonInstallNamespace(ctx, migration)
	if err != nil {
		return err
	}
	managedClusterMigrationToEvent.ManagedServiceAccountInstallNamespace = installNamespace

	payloadToBytes, err := json.Marshal(managedClusterMigrationToEvent)
	if err != nil {
		return fmt.Errorf("failed to marshal managed cluster migration to event(%v) - %w",
			managedClusterMigrationToEvent, err)
	}

	eventType := constants.MigrationTargetMsgKey
	migrationId := string(migration.GetUID())
	evt := utils.ToMigrationEvent(eventType, constants.CloudEventGlobalHubClusterName, migration.Spec.To,
		migrationId, stage, getTimeout(stage), payloadToBytes)
	if err := m.sendMigrationEvent(ctx, evt); err != nil {
		return fmt.Errorf("failed to sync managedclustermigration event(%s) from source(%s) to destination(%s) - %w",
			eventType, constants.CloudEventGlobalHubClusterName, migration.Spec.To, err)
	}
	return nil
}

// SetupMigrationStageTimeout reads the SupportedConfigs field and sets custom timeouts
func (m *ClusterMigrationController) SetupMigrationStageTimeout(mcm *migrationv1alpha1.ManagedClusterMigration) error {
	// Check if StageTimeout is specified in SupportedConfigs
	if mcm.Spec.SupportedConfigs != nil && mcm.Spec.SupportedConfigs.StageTimeout != nil {
		// Set the timeout value to all timeout variables
		migratingTimeout = mcm.Spec.SupportedConfigs.StageTimeout.Duration
		registeringTimeout = mcm.Spec.SupportedConfigs.StageTimeout.Duration
		cleaningTimeout = mcm.Spec.SupportedConfigs.StageTimeout.Duration
		rollbackingTimeout = mcm.Spec.SupportedConfigs.StageTimeout.Duration

		log.Infof("set migration: %v timeouts to %v", mcm.Name, migratingTimeout)
	} else {
		migratingTimeout = 5 * time.Minute
		rollbackingTimeout = migratingTimeout
		cleaningTimeout = migratingTimeout
		registeringTimeout = 12 * time.Minute
	}
	return nil
}

func getTimeout(stage string) time.Duration {
	switch stage {
	case migrationv1alpha1.PhaseRollbacking:
		return rollbackingTimeout
	case migrationv1alpha1.PhaseRegistering:
		return registeringTimeout
	case migrationv1alpha1.PhaseCleaning:
		return cleaningTimeout
	default:
		return migratingTimeout
	}
}

func (m *ClusterMigrationController) sendMigrationEvent(ctx context.Context, evt cloudevents.Event) error {
	if m.migrationTopic != "" {
		ctx = cecontext.WithTopic(ctx, m.migrationTopic)
	}
	return m.SendEvent(ctx, evt)
}

func setRetry(mcm *migrationv1alpha1.ManagedClusterMigration, stage string, condType string, hubName string) {
	currentCond := meta.FindStatusCondition(mcm.Status.Conditions, condType)
	if currentCond == nil {
		log.Infof("condition %s not initialized for hub %s, stage %s", condType, hubName, stage)
		return
	}

	stageState := getStageState(string(mcm.GetUID()), hubName, stage)
	if stageState == nil {
		log.Warnf("stage state not initialized for hub %s, stage %s", hubName, stage)
		return
	}

	if !stageState.started {
		log.Warnf("stage %s is not started(%v) for hub %s, return", stage, stageState.started, hubName)
		return
	}

	retryInterval := getTimeout(stage) / RETRY_TIMES
	timeSinceLastStartTime := time.Since(stageState.lastStartTime)
	if timeSinceLastStartTime >= retryInterval {
		stageState.started = false
		log.Infof("retry for stage %s on hub %s after %v", stage, hubName, timeSinceLastStartTime)
	}
}
