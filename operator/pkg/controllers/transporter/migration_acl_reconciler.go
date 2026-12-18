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
	"fmt"
	"strings"

	kafkav1beta2 "github.com/RedHatInsights/strimzi-client-go/apis/kafka.strimzi.io/v1beta2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	operatorv1alpha4 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/config"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/controllers/transporter/protocol"
	"github.com/stolostron/multicluster-global-hub/pkg/constants"
	"github.com/stolostron/multicluster-global-hub/pkg/logger"
)

var migrationACLLog = logger.DefaultZapLogger()

// +kubebuilder:rbac:groups=global-hub.open-cluster-management.io,resources=managedclustermigrations,verbs=get;list
// +kubebuilder:rbac:groups=global-hub.open-cluster-management.io,resources=managedclustermigrations,verbs=watch
// +kubebuilder:rbac:groups=kafka.strimzi.io,resources=kafkausers,verbs=get;update;list;watch

type MigrationACLReconciler struct {
	mgr ctrl.Manager
	client.Client
}

func (r *MigrationACLReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if config.IsBYOKafka() {
		return ctrl.Result{}, nil
	}

	mgh, err := config.GetMulticlusterGlobalHub(ctx, r.Client)
	if err != nil || mgh == nil || config.IsPaused(mgh) {
		return ctrl.Result{}, err
	}

	// Only migrations in the global hub namespace are honored. A ManagedClusterMigration created
	// elsewhere (for example by a namespace tenant through OLM-aggregated edit rights) must not
	// grant or revoke Kafka ACLs of managed hubs (CVE-2026-133354).
	namespace := mgh.GetNamespace()
	if req.Namespace != namespace {
		migrationACLLog.Warnw("ignoring ManagedClusterMigration outside the global hub namespace",
			"migration", req.String(), "globalHubNamespace", namespace)
		return ctrl.Result{}, nil
	}

	migration := &migrationv1alpha1.ManagedClusterMigration{}
	if err := r.Get(ctx, req.NamespacedName, migration); err != nil {
		if apierrors.IsNotFound(err) {
			// Migration was deleted; re-sync all managed hub KafkaUsers so revoked ACLs
			// are cleaned up even though the trigger object's Spec.From is gone.
			if err := r.syncAllMigrationACLs(ctx, mgh, namespace); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get ManagedClusterMigration %s: %w", req.NamespacedName, err)
	}

	if err := r.syncMigrationWriteACLs(ctx, mgh, namespace, migration.Spec.From); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.syncMigrationReadACLs(ctx, mgh, namespace, migration.Spec.From, migration.Spec.To); err != nil {
		return ctrl.Result{}, err
	}
	if migration.Status.Phase == migrationv1alpha1.PhaseDeploying {
		migrationACLLog.Infow("synced migration ACLs",
			"migration", req.Name, "fromHub", migration.Spec.From,
			"toHub", migration.Spec.To, "phase", migration.Status.Phase)
	}
	return ctrl.Result{}, nil
}

func (r *MigrationACLReconciler) syncMigrationWriteACLs(
	ctx context.Context,
	mgh *operatorv1alpha4.MulticlusterGlobalHub,
	namespace string,
	triggerFromHub string,
) error {
	list := &migrationv1alpha1.ManagedClusterMigrationList{}
	if err := r.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("failed to list ManagedClusterMigration resources: %w", err)
	}

	needed := deployingSourceHubs(list)
	hubsToSync := hubsToSyncForMigration(triggerFromHub, needed)
	for _, fromHub := range hubsToSync {
		_, grant := needed[fromHub]
		if err := protocol.SyncMigrationWriteACL(r.mgr, mgh, fromHub, grant, protocol.WithContext(ctx)); err != nil {
			return fmt.Errorf("failed to sync migration write ACL for hub %q: %w", fromHub, err)
		}
	}
	return nil
}

func (r *MigrationACLReconciler) syncMigrationReadACLs(
	ctx context.Context,
	mgh *operatorv1alpha4.MulticlusterGlobalHub,
	namespace string,
	triggerFromHub, triggerToHub string,
) error {
	list := &migrationv1alpha1.ManagedClusterMigrationList{}
	if err := r.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("failed to list ManagedClusterMigration resources: %w", err)
	}

	needed := activeMigrationHubs(list)
	hubsToSync := sets.NewString()
	if triggerFromHub != "" {
		hubsToSync.Insert(triggerFromHub)
	}
	if triggerToHub != "" {
		hubsToSync.Insert(triggerToHub)
	}
	for hub := range needed {
		hubsToSync.Insert(hub)
	}
	for _, hub := range hubsToSync.UnsortedList() {
		_, grant := needed[hub]
		if err := protocol.SyncMigrationReadACL(r.mgr, mgh, hub, grant, protocol.WithContext(ctx)); err != nil {
			return fmt.Errorf("failed to sync migration read ACL for hub %q: %w", hub, err)
		}
	}
	return nil
}

func (r *MigrationACLReconciler) syncAllMigrationACLs(
	ctx context.Context,
	mgh *operatorv1alpha4.MulticlusterGlobalHub,
	namespace string,
) error {
	list := &migrationv1alpha1.ManagedClusterMigrationList{}
	if err := r.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("failed to list ManagedClusterMigration resources: %w", err)
	}
	writeNeeded := deployingSourceHubs(list)
	readNeeded := activeMigrationHubs(list)

	kafkaUsers := &kafkav1beta2.KafkaUserList{}
	if err := r.List(ctx, kafkaUsers, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("failed to list KafkaUser resources: %w", err)
	}

	for i := range kafkaUsers.Items {
		hub, ok := managedHubFromKafkaUser(&kafkaUsers.Items[i])
		if !ok {
			continue
		}
		_, grantWrite := writeNeeded[hub]
		if err := protocol.SyncMigrationWriteACL(r.mgr, mgh, hub, grantWrite, protocol.WithContext(ctx)); err != nil {
			return fmt.Errorf("failed to sync migration write ACL for hub %q: %w", hub, err)
		}
		_, grantRead := readNeeded[hub]
		if err := protocol.SyncMigrationReadACL(r.mgr, mgh, hub, grantRead, protocol.WithContext(ctx)); err != nil {
			return fmt.Errorf("failed to sync migration read ACL for hub %q: %w", hub, err)
		}
	}
	return nil
}

func deployingSourceHubs(list *migrationv1alpha1.ManagedClusterMigrationList) map[string]struct{} {
	needed := make(map[string]struct{})
	for i := range list.Items {
		addDeployingSourceHub(needed, &list.Items[i])
	}
	return needed
}

func addDeployingSourceHub(needed map[string]struct{}, mcm *migrationv1alpha1.ManagedClusterMigration) {
	if mcm == nil || mcm.DeletionTimestamp != nil {
		return
	}
	if mcm.Status.Phase == migrationv1alpha1.PhaseDeploying {
		needed[mcm.Spec.From] = struct{}{}
	}
}

func hubsToSyncForMigration(fromHub string, needed map[string]struct{}) []string {
	hubs := sets.NewString()
	if fromHub != "" {
		hubs.Insert(fromHub)
	}
	for hub := range needed {
		hubs.Insert(hub)
	}
	return hubs.UnsortedList()
}

func activeMigrationHubs(list *migrationv1alpha1.ManagedClusterMigrationList) map[string]struct{} {
	needed := make(map[string]struct{})
	for i := range list.Items {
		mcm := &list.Items[i]
		if mcm.DeletionTimestamp != nil {
			continue
		}
		switch mcm.Status.Phase {
		case migrationv1alpha1.PhaseCompleted, migrationv1alpha1.PhaseFailed:
			continue
		}
		needed[mcm.Spec.From] = struct{}{}
		needed[mcm.Spec.To] = struct{}{}
	}
	return needed
}

func managedHubFromKafkaUser(user *kafkav1beta2.KafkaUser) (string, bool) {
	if user.Name == protocol.DefaultGlobalHubKafkaUserName {
		return "", false
	}
	if !strings.HasSuffix(user.Name, "-kafka-user") {
		return "", false
	}
	fromHub := strings.TrimSuffix(user.Name, "-kafka-user")
	if fromHub == constants.LocalClusterName || fromHub == config.GetLocalClusterName() {
		return "", false
	}
	return fromHub, true
}

func (r *MigrationACLReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("migration-transport-acl").
		For(&migrationv1alpha1.ManagedClusterMigration{},
			builder.WithPredicates(config.OperatorNamespacePred)).
		Complete(r)
}

func setupMigrationACLReconciler(mgr ctrl.Manager) error {
	if migrationACLControllerStarted {
		return nil
	}
	reconciler := &MigrationACLReconciler{
		mgr:    mgr,
		Client: mgr.GetClient(),
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		return err
	}
	migrationACLControllerStarted = true
	return nil
}

var migrationACLControllerStarted bool
