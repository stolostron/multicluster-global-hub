package constants

import "strings"

// global hub common constants
const (
	// GHDefaultNamespace defines default namespace for ACM hub and Global hub operator and manager
	GHDefaultNamespace = "multicluster-global-hub"
	// GHAgentNamespace defines global hub agent namespace
	GHAgentNamespace = "multicluster-global-hub-agent"
	// ManagerDeploymentName define the global hub manager deployment name
	ManagerDeploymentName = "multicluster-global-hub-manager"
	// AgentDeploymentName define the global hub agent deployment name
	AgentDeploymentName = "multicluster-global-hub-agent"
	// InventoryDeploymentName define the common inventory api deployment name
	InventoryDeploymentName = "inventory-api"
	InventoryRouteName      = "inventory-api"

	// GHConfigCMName is the name of configmap that stores important global hub settings
	// eg. logLevel for both operator and manager.
	GHConfigCMName = "multicluster-global-hub-config"

	// GHAgentConfigCMName is the name of configmap that stores important global hub settings
	// eg. aggregationLevel and enableLocalPolicy.
	GHAgentConfigCMName = "multicluster-global-hub-agent-config"
	// OpenShift console namespace
	OpenShiftConsoleNamespace = "openshift-console"
	// OpenShift console route name
	OpenShiftConsoleRouteName = "console"
	// Observability grafana namespace
	ObservabilityNamespace = "open-cluster-management-observability"
	// Observability grafana route name
	ObservabilityGrafanaRouteName = "grafana"

	DefaultAgentQPS   = float32(150)
	DefaultAgentBurst = 300

	DefaultClusterId = "00000000-0000-0000-0000-000000000000"

	BackupKey             = "cluster.open-cluster-management.io/backup"
	BackupVolumnKey       = "cluster.open-cluster-management.io/backup-hub-pvc"
	BackupExcludeKey      = "velero.io/exclude-from-backup"
	BackupActivationValue = "cluster-activation"
	BackupGlobalHubValue  = "globalhub"

	PostgresPvcLabelKey   = "component"
	PostgresPvcLabelValue = "multicluster-global-hub-operator"

	// These annotation used to do prehook when backup pvc, which is provided by volsync
	BackupPvcCopyTrigger       = "volsync.backube/copy-trigger"
	BackupPvcUserCopyTrigger   = "volsync.backube/use-copy-trigger"
	BackupPvcLatestCopyStatus  = "volsync.backube/latest-copy-status"
	BackupPvcWaitingForTrigger = "WaitingForTrigger"
	BackupPvcCompletedTrigger  = "Completed"
	BackupPvcLatestCopyTrigger = "volsync.backube/latest-copy-trigger"

	// The managedclusteraddon for Global Hub Agent
	GHManagedClusterAddonName = "multicluster-global-hub-controller"
	// GHHostedAddonPlacementName selects clusters whose hosted add-ons need Global Hub's deployment config.
	GHHostedAddonPlacementName = "non-default-cluster"
)

const (
	// migration timeout for each stage
	MigrationStageTimeout = "stageTimeout"
)

// const (
// 	// GHAgentDeployModeLabelKey is to indicate which deploy mode the agent is installed.
// 	GHAgentDeployModeLabelKey = "global-hub.open-cluster-management.io/agent-deploy-mode"
// 	// GHAgentDeployModeHosted is to install agent in Hosted mode
// 	GHAgentDeployModeHosted = "Hosted"
// 	// GHAgentDeployModeDefault is to install agent in Default mode
// 	GHAgentDeployModeDefault = "Default"
// 	// GHAgentDeployModeNone is to not install agent
// 	GHAgentDeployModeNone = "None"
// )

const (
	// GHDeployModeLabelKey is to indicate which deploy mode of the importing cluster
	GHDeployModeLabelKey = "global-hub.open-cluster-management.io/deploy-mode"
	// GHDeployModeHosted is to install agent in hosted mode
	GHDeployModeHosted = "hosted"
	// GHDeployModeDefault is to install agent in default mode
	GHDeployModeDefault = "default"
	// GHHubRoleLabelKey is to indicate the hub role for Hub HA
	GHHubRoleLabelKey = "global-hub.open-cluster-management.io/hub-role"
	// GHHubRoleActive indicates this is an active ACM hub in HA setup
	GHHubRoleActive = "active"
	// GHHubRoleStandby indicates this is a standby ACM hub in HA setup
	GHHubRoleStandby = "standby"
)

const (
	// AnnotationONMulticlusterHub indicates the addons are running on a hub cluster
	AnnotationONMulticlusterHub = "addon.open-cluster-management.io/on-multicluster-hub"
	// AnnotationPolicyONMulticlusterHub indicates the policy spec sync is running on a hub cluster
	AnnotationPolicyONMulticlusterHub = "policy.open-cluster-management.io/sync-policies-on-multicluster-hub"
	// AnnotationAddonHostingClusterName is the annotation for indicating the hosting cluster name in the addon
	AnnotationAddonHostingClusterName = "addon.open-cluster-management.io/hosting-cluster-name"
	// AnnotationClusterHostingClusterName is the annotation for indicating the hosting cluster name in the cluster
	AnnotationClusterHostingClusterName        = "import.open-cluster-management.io/hosting-cluster-name"
	AnnotationClusterDeployMode                = "import.open-cluster-management.io/klusterlet-deploy-mode"
	AnnotationClusterKlusterletDeployNamespace = "import.open-cluster-management.io/klusterlet-namespace"
	ClusterDeployModeHosted                    = "Hosted"
	ClusterDeployModeDefault                   = "Default"
)

const (
	LocalClusterName = "local-cluster"
	// lock the database
	LockId = "1"
)

// global hub transport and storage secret and configmap names
const (
	GHTransportSecretName     = "multicluster-global-hub-transport" // #nosec G101
	GHStorageSecretName       = "multicluster-global-hub-storage"   // #nosec G101
	KafkaCertSecretName       = "kafka-certs-secret"                // #nosec G101
	GHDefaultStorageRetention = "18m"                               // 18 months
)

// GHTransportSecretNameForCluster is the BYO Kafka secret for a managed hub.
// The shared secret GHTransportSecretName is used for the manager (empty clusterName).
func GHTransportSecretNameForCluster(clusterName string) string {
	if clusterName == "" {
		return GHTransportSecretName
	}
	return GHTransportSecretName + "-" + clusterName
}

// IsGHTransportSecret reports whether name is the shared BYO transport secret
// or a per-hub secret named multicluster-global-hub-transport-<cluster>.
func IsGHTransportSecret(name string) bool {
	return name == GHTransportSecretName || strings.HasPrefix(name, GHTransportSecretName+"-")
}

// ClusterNameFromGHTransportSecret returns the hub name encoded in a per-hub
// BYO transport secret, or empty for the shared secret / unrelated names.
func ClusterNameFromGHTransportSecret(name string) string {
	prefix := GHTransportSecretName + "-"
	if !strings.HasPrefix(name, prefix) {
		return ""
	}
	return strings.TrimPrefix(name, prefix)
}

// the global hub transport config secret for manager and agent
const (
	GHTransportConfigSecret = "transport-config" // #nosec G101
	GHStorageConfigSecret   = "storage-config"   // #nosec G101
)

// global hub console secret/configmap names
const (
	CustomAlertName      = "multicluster-global-hub-custom-alerting"
	CustomGrafanaIniName = "multicluster-global-hub-custom-grafana-config"
)

const (
	// identify the resource is managed by
	GlobalHubOwnerLabelKey      = "global-hub.open-cluster-management.io/managed-by"
	GlobalHubOwnerLabelVal      = "global-hub"
	GlobalHubAddonOwnerLabelVal = "global-hub-addon"
	GHAgentOwnerLabelValue      = "global-hub-agent"
	GHOperatorOwnerLabelVal     = "global-hub-operator"
	GlobalHubMetricsLabel       = "global-hub.open-cluster-management.io/metrics-resource"
)

// store all the annotations
const (
	// identify the managed cluster is managed by the specified managed hub cluster
	ManagedClusterManagedByAnnotation = "global-hub.open-cluster-management.io/managed-by"
	// identy the kafka is upgrade from zookeeper mode
	UpgradeKafkaFromZookeeperAnnotation = "global-hub.open-cluster-management.io/upgrade-from-zookeeper"
	// kafka-cluster-id save the current kafka cluster id
	KafkaClusterIdAnnotation = "global-hub.open-cluster-management.io/kafka-cluster-id" // #nosec G101
)

// store all the finalizers
const (
	// The finalizer is only for the global hub to cleanup resources.
	GlobalHubCleanupFinalizer = "global-hub.open-cluster-management.io/resource-cleanup"

	// indicate the removing the global hub finalizer, shouldn't add it back to the resource
	// the value is a timestamp which is the expiration time of this label
	GlobalHubFinalizerRemovingDeadline = "global-hub.open-cluster-management.io/finalizer-removing-deadline"
)

// store hub installation constants
const (
	MultiClusterHubKind         = "MultiClusterHub"
	ManagedClusterKind          = "ManagedCluster"
	ManagedClusterMigrationKind = "ManagedClusterMigration"
	ClusterGroupUpgradeKind     = "ClusterGroupUpgrade"
	PolicyKind                  = "Policy"

	// VersionClusterClaimName is a claim to record the ACM version
	VersionClusterClaimName = "version.open-cluster-management.io"
	// HubClusterClaimName is a claim to record the ACM Hub
	HubClusterClaimName = "hub.open-cluster-management.io"
	// ClusterIdClaimName is a claim to record the cluster id
	ClusterIdClaimName = "id.k8s.io"
	// the value of the HubClusterClaimName ClusterClaim
	HubNotInstalled         = "NotInstalled"
	HubInstalledByUser      = "InstalledByUser"
	HubInstalledByGlobalHub = "InstalledByGlobalHub"
)

// Spec message types: global hub to managed hub, managed hub to managed hub(migration)
const (

	// ResyncMsgKey - request resync from the managed hub
	ResyncMsgKey = "Resync"

	// HubStatusUpdateMsgKey - hub state update message for Hub HA failover
	HubStatusUpdateMsgKey = "HubStatusUpdate"

	// ManagedClustersLabelsMsgKey - managed clusters labels message key.
	ManagedClustersLabelsMsgKey = "ManagedClustersLabels"

	// Deprecated: use enum.ManagedClusterMigrationType for all migration events
	MigrationSourceMsgKey = "MigrationSourceHubCluster"
	MigrationTargetMsgKey = "MigrationTargetHubCluster"

	// GenericSpecMsgKey is the generic spec message key for the bundle
	GenericSpecMsgKey = "Generic"

	// HubHAResourcesMsgKey is the message key for Hub HA resource synchronization
	HubHAResourcesMsgKey = "HubHAResources"
)

// Hub status constants for Hub HA failover
const (
	HubStatusActive   = "active"
	HubStatusInactive = "inactive"
)

// event exporter reference object label keys
const (
	// the label is added by the event exporter
	PolicyEventRootPolicyIdLabelKey = "policy.open-cluster-management.io/root-policy-id"
	// the label is added by the event exporter
	PolicyEventClusterIdLabelKey = "policy.open-cluster-management.io/cluster-id"
	// the label is added by the event exporter
	PolicyEventComplianceLabelKey = "policy.open-cluster-management.io/compliance"

	// the label is from the reference object itself
	PolicyEventRootPolicyNameLabelKey = "policy.open-cluster-management.io/root-policy"
	// the label is from the reference object itself
	PolicyEventClusterNameLabelKey = "policy.open-cluster-management.io/cluster-name"
)

const (
	// Managedcluster imported status type
	ManagedClusterImportSucceeded = "ManagedClusterImportSucceeded"
)

const (
	// ManagedClusterMigrating is under migrating so the global hub agent ignore reporting the status for the cluster
	ManagedClusterMigrating = "global-hub.open-cluster-management.io/migrating"
	// KlusterletAddonConfigAnnotation is an annotation which contains klusterletAddonConfig object
	KlusterletAddonConfigAnnotation = "global-hub.open-cluster-management.io/klusterlet-addon-config"

	// cloudevent source for global hub
	CloudEventGlobalHubClusterName = "global-hub"
	// Migration CloudEvents extension keys
	CloudEventExtensionKeyMigrationId    = "migrationid"
	CloudEventExtensionKeyMigrationStage = "migrationstage"
	CloudEventExtensionKeyExpireTime     = "expirytime"
	// LabelKeyIsManagedServiceAccount is from     managed-serviceaccount/pkg/common/constants.go
	LabelKeyIsManagedServiceAccount = "authentication.open-cluster-management.io/is-managed-serviceaccount"
)

const (
	// InventoryResourceCreatingAnnotationlKey indicates the request is a create request
	InventoryResourceCreatingAnnotationlKey = "global-hub.open-cluster-management.io/inventory-resource-creating"
	// InventoryResourceFinalizer is added into managedcluster and policy for resource cleanup
	InventoryResourceFinalizer = "global-hub.open-cluster-management.io/inventory-resource-cleanup"
)

const (
	// MigrationRequestAnnotationKey is the annotation key used on ManagedClusterMigration CR
	// to request re-execution of a migration phase. When a migration is in Failed state,
	// users can add this annotation with MigrationRollbackAnnotationValue to trigger
	// a retry of the rollback process.
	MigrationRequestAnnotationKey = "global-hub.open-cluster-management.io/migration-request"
	// MigrationRollbackAnnotationValue is the annotation value that triggers a rollback retry.
	// When set on a Failed migration CR with MigrationRequestAnnotationKey, the controller
	// will re-execute the rollback phase to restore the system to its previous state.
	MigrationRollbackAnnotationValue = "rollback"
)

// HA configuration constants
const (
	HAConfigMsgKey = "HAConfig"
)

// global hub agent constants
const (
	GHClusterManagementAddonName = "multicluster-global-hub-controller"
)

// DeployMode is a custom type for the deploy-mode flag.
type DeployMode string

const (
	// DefaultMode represents the default deploy mode.
	DefaultMode DeployMode = "default"
	// LocalMode represents the local deploy mode.
	LocalMode DeployMode = "local"
	// StandaloneMode represents the standalone deploy mode.
	StandaloneMode DeployMode = "standalone"
)

// EventSendMode defines the event sending mode
type EventSendMode string

const (
	// EventSendModeBatch sends all events as a bundle in single CloudEvent
	EventSendModeBatch EventSendMode = "batch"
	// EventSendModeSingle sends each event as separate CloudEvent
	EventSendModeSingle EventSendMode = "single"
)

// CloudEvent extensions for event mode identification
const (
	// CloudEventExtensionSendMode indicates whether this is a batch or single event
	CloudEventExtensionSendMode = "sendmode"
)

// store kafka related constants
const (
	// TopicMetadataRefreshInterval is 1 min to quickly respond to topic changes for the global hub manager only.
	// the default value is 5 mins in Kafka
	// apply to the topic.metadata.refresh.interval.ms and metadata.max.age.ms settings in the consumer config.
	TopicMetadataRefreshInterval = 1 * 60 * 1000 // 1 min
)
