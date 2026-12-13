// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package migration

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	workv1 "open-cluster-management.io/api/work/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stolostron/multicluster-global-hub/pkg/bundle/migration"
)

const (
	migrationWorkBaselineAnnotation = "global-hub.open-cluster-management.io/migration-work-baseline"
	migrationWorkAppliedAnnotation  = "global-hub.open-cluster-management.io/migration-work-applied"

	klusterletAgentNamespace = "open-cluster-management-agent"

	// The spoke's own bootstrap credential and the current-hub copy the MultipleHubs
	// strategy requires. Without the current-hub secret the klusterlet keeps its
	// existing connection and never fails over to the target hub.
	sourceBootstrapKubeconfigName     = "bootstrap-hub-kubeconfig"
	currentHubBootstrapKubeconfigName = sourceBootstrapKubeconfigName + "-current-hub"

	baseCutoverReserve       = 20 * time.Second
	perClusterCutoverReserve = 2 * time.Second
	maxCutoverReserve        = 90 * time.Second
	windowAckTimeout         = 60 * time.Second
	windowCloseTimeout       = 60 * time.Second
)

type sourceWorkBaseline struct {
	MigrationID         string          `json:"migrationID"`
	BootstrapSecretName string          `json:"bootstrapSecretName"`
	SecretExisted       bool            `json:"secretExisted"`
	KubeconfigAbsent    bool            `json:"kubeconfigAbsent,omitempty"`
	OriginalKubeconfig  string          `json:"originalKubeconfig,omitempty"`
	FeatureGates        json.RawMessage `json:"featureGates,omitempty"`
	BootstrapKubeConfig json.RawMessage `json:"bootstrapKubeConfigs,omitempty"`
	AddedCurrentHub     bool            `json:"addedCurrentHub,omitempty"`
}

func acmReleaseVersion(version string) (int, int, bool) {
	v := strings.TrimPrefix(strings.TrimSpace(version), "v")
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minorStr := parts[1]
	if idx := strings.IndexAny(minorStr, "-+"); idx >= 0 {
		minorStr = minorStr[:idx]
	}
	minor, err2 := strconv.Atoi(minorStr)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return major, minor, true
}

func isACM213(version string) bool {
	major, minor, ok := acmReleaseVersion(version)
	return ok && major == 2 && minor == 13
}

// sourceWorkMutationSupported returns true on ACM 2.17+ and ACM 5+, where the
// import controller preserves existing klusterlet works under disable-auto-import.
// ACM 2.14–2.16 stay on the legacy KlusterletConfig annotation path.
func sourceWorkMutationSupported(version string) bool {
	major, minor, ok := acmReleaseVersion(version)
	if !ok {
		return false
	}
	return major >= 5 || (major == 2 && minor >= 17)
}

func sourceWorkKey(cluster string) client.ObjectKey {
	return client.ObjectKey{Namespace: cluster, Name: cluster + "-klusterlet"}
}

func (s *MigrationSourceSyncer) migrationSourceClient() (client.Client, error) {
	if s.restConfig == nil {
		return s.client, nil
	}
	c, err := client.New(s.restConfig, client.Options{
		Scheme: s.client.Scheme(),
		Mapper: s.client.RESTMapper(),
	})
	if err != nil {
		return nil, fmt.Errorf("create direct migration source client: %w", err)
	}
	return c, nil
}

// sourceWorkPollBudget reserves batch-scaled cutover time so the Applied poll
// never consumes the stage deadline and leaves HubAcceptsClient updates racing rollback.
func sourceWorkPollBudget(ctx context.Context, clusterCount int) (time.Duration, error) {
	if clusterCount < 1 {
		clusterCount = 1
	}
	reserve := baseCutoverReserve + time.Duration(clusterCount)*perClusterCutoverReserve
	if reserve > maxCutoverReserve {
		reserve = maxCutoverReserve
	}
	remaining := remainingExpireTime(expireTimeFromContext(ctx))
	budget := remaining - reserve
	if budget <= 0 {
		return 0, fmt.Errorf("insufficient time remaining (%s) for %d-cluster cutover reserve (%s)",
			remaining.Truncate(time.Second), clusterCount, reserve)
	}
	return budget, nil
}

func sourceWorkAllReadOnly(work *workv1.ManifestWork) bool {
	if len(work.Spec.ManifestConfigs) == 0 {
		return false
	}
	for _, cfg := range work.Spec.ManifestConfigs {
		if cfg.UpdateStrategy == nil || cfg.UpdateStrategy.Type != workv1.UpdateStrategyTypeReadOnly {
			return false
		}
	}
	return true
}

func sourceWorkTargetsWritable(work *workv1.ManifestWork, bootstrapSecret, klusterletName string) bool {
	secretFound, klusterletFound := false, false
	for _, cfg := range work.Spec.ManifestConfigs {
		id := cfg.ResourceIdentifier
		writable := cfg.UpdateStrategy == nil || cfg.UpdateStrategy.Type != workv1.UpdateStrategyTypeReadOnly
		if id.Group == "" && id.Resource == "secrets" && id.Namespace == klusterletAgentNamespace && id.Name == bootstrapSecret {
			if !writable {
				return false
			}
			secretFound = true
		}
		if id.Group == "operator.open-cluster-management.io" && id.Resource == "klusterlets" && id.Namespace == "" && id.Name == klusterletName {
			if !writable {
				return false
			}
			klusterletFound = true
		}
	}
	return secretFound && klusterletFound
}

const appliedRequestKey = "global-hub.open-cluster-management.io/migration-applied-request"

func sourceWorkAppliedValue(migrationID string, generation int64) string {
	return fmt.Sprintf("%s %d", migrationID, generation)
}

func sourceWorkAppliedGeneration(work *workv1.ManifestWork, migrationID string) (int64, bool) {
	raw := work.Annotations[migrationWorkAppliedAnnotation]
	parts := strings.Fields(raw)
	if len(parts) != 2 || parts[0] != migrationID {
		return 0, false
	}
	gen, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || gen < 1 {
		return 0, false
	}
	return gen, true
}

func decodeSourceWork(work *workv1.ManifestWork) ([]*unstructured.Unstructured, int, error) {
	objs := make([]*unstructured.Unstructured, 0, len(work.Spec.Workload.Manifests))
	klusterletIdx := -1
	for i, m := range work.Spec.Workload.Manifests {
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(m.Raw, &obj.Object); err != nil {
			return nil, -1, fmt.Errorf("decode manifest %d: %w", i, err)
		}
		if obj.GetAPIVersion() == "operator.open-cluster-management.io/v1" && obj.GetKind() == "Klusterlet" {
			if klusterletIdx >= 0 {
				return nil, -1, fmt.Errorf("duplicate Klusterlet manifest in work %s/%s", work.Namespace, work.Name)
			}
			klusterletIdx = i
		}
		objs = append(objs, obj)
	}
	if klusterletIdx < 0 {
		return nil, -1, fmt.Errorf("klusterlet manifest not found in work %s/%s", work.Namespace, work.Name)
	}
	return objs, klusterletIdx, nil
}

func secretManifestIndex(objs []*unstructured.Unstructured, name string) int {
	for i, obj := range objs {
		if obj.GetAPIVersion() == "v1" && obj.GetKind() == "Secret" &&
			obj.GetNamespace() == klusterletAgentNamespace && obj.GetName() == name {
			return i
		}
	}
	return -1
}

func sourceCredential(objs []*unstructured.Unstructured) (string, error) {
	i := secretManifestIndex(objs, sourceBootstrapKubeconfigName)
	if i < 0 {
		return "", fmt.Errorf("source work is missing %s", sourceBootstrapKubeconfigName)
	}
	s, _, err := unstructured.NestedString(objs[i].Object, "data", "kubeconfig")
	if err != nil {
		return "", fmt.Errorf("read source bootstrap credential: %w", err)
	}
	if data, err := base64.StdEncoding.DecodeString(s); err != nil || len(data) == 0 {
		return "", fmt.Errorf("source work has no usable %s credential", sourceBootstrapKubeconfigName)
	}
	return s, nil
}

// validateMigrationSourceWorks preflights every cluster in the batch before any
// cluster/secret mutation so one incompatible work never leaves a partial batch.
func (s *MigrationSourceSyncer) validateMigrationSourceWorks(
	ctx context.Context, clusters []string, event *migration.MigrationSourceBundle,
) error {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return err
	}
	var errs []string
	for _, cluster := range clusters {
		work := &workv1.ManifestWork{}
		if err := apiClient.Get(ctx, sourceWorkKey(cluster), work); err != nil {
			errs = append(errs, fmt.Sprintf("%s: read klusterlet work: %v", cluster, err))
			continue
		}
		if work.UID == "" || !work.DeletionTimestamp.IsZero() {
			errs = append(errs, fmt.Sprintf("%s: klusterlet work missing UID or deleting", cluster))
			continue
		}
		if rawBase := work.Annotations[migrationWorkBaselineAnnotation]; rawBase != "" {
			var base sourceWorkBaseline
			if err := json.Unmarshal([]byte(rawBase), &base); err != nil || (base.MigrationID != "" && base.MigrationID != event.MigrationId) {
				errs = append(errs, fmt.Sprintf("%s: klusterlet work has conflicting migration baseline", cluster))
				continue
			}
		}
		objs, _, err := decodeSourceWork(work)
		if err == nil {
			_, err = sourceCredential(objs)
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", cluster, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("source work preflight failed: %s", strings.Join(errs, "; "))
	}
	return nil
}

// prepareMigrationSourceWork writes the target bootstrap Secret and Klusterlet
// MultipleHubs configuration into the existing klusterlet ManifestWork while it
// is still ReadOnly, recording the original baseline for rollback.
func (s *MigrationSourceSyncer) prepareMigrationSourceWork(
	ctx context.Context, cluster string, event *migration.MigrationSourceBundle, secret *corev1.Secret,
) (*workv1.ManifestWork, string, error) {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return nil, "", err
	}
	var result *workv1.ManifestWork
	var klusterletName string
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		work := &workv1.ManifestWork{}
		if err := apiClient.Get(ctx, sourceWorkKey(cluster), work); err != nil {
			return fmt.Errorf("read source klusterlet work %s: %w", cluster, err)
		}
		objs, klIdx, err := decodeSourceWork(work)
		if err != nil {
			return err
		}
		klObj := objs[klIdx]
		klusterletName = klObj.GetName()

		// The klusterlet can only abandon the source hub if its current-hub
		// bootstrap kubeconfig is part of the payload; require the source secret.
		currentHubKubeconfig, err := sourceCredential(objs)
		if err != nil {
			return err
		}

		if work.Annotations == nil {
			work.Annotations = map[string]string{}
		}
		// Record baseline once per migration so retries never overwrite the original source config.
		if work.Annotations[migrationWorkBaselineAnnotation] == "" {
			base := sourceWorkBaseline{
				MigrationID:         event.MigrationId,
				BootstrapSecretName: secret.Name,
				AddedCurrentHub:     secretManifestIndex(objs, currentHubBootstrapKubeconfigName) < 0,
			}
			if sIdx := secretManifestIndex(objs, secret.Name); sIdx >= 0 {
				base.SecretExisted = true
				orig, found, err := unstructured.NestedString(objs[sIdx].Object, "data", "kubeconfig")
				if err != nil {
					return fmt.Errorf("read target Secret kubeconfig: %w", err)
				}
				base.OriginalKubeconfig, base.KubeconfigAbsent = orig, !found
			}
			if reg, found, err := unstructured.NestedMap(klObj.Object, "spec", "registrationConfiguration"); err != nil {
				return fmt.Errorf("capture registrationConfiguration: %w", err)
			} else if found {
				if fg, ok := reg["featureGates"]; ok {
					base.FeatureGates, err = json.Marshal(fg)
					if err != nil {
						return fmt.Errorf("capture featureGates: %w", err)
					}
				}
				if bk, ok := reg["bootstrapKubeConfigs"]; ok {
					base.BootstrapKubeConfig, err = json.Marshal(bk)
					if err != nil {
						return fmt.Errorf("capture bootstrapKubeConfigs: %w", err)
					}
				}
			}
			rawBase, err := json.Marshal(base)
			if err != nil {
				return fmt.Errorf("marshal migration baseline: %w", err)
			}
			work.Annotations[migrationWorkBaselineAnnotation] = string(rawBase)
		}

		// Upsert target bootstrap Secret manifest.
		encodedKubeconfig := base64.StdEncoding.EncodeToString(secret.Data["kubeconfig"])
		secretObj := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]interface{}{
				"name":      secret.Name,
				"namespace": klusterletAgentNamespace,
			},
			"type": "Opaque",
			"data": map[string]interface{}{
				"kubeconfig": encodedKubeconfig,
			},
		}}
		secretRaw, err := json.Marshal(secretObj.Object)
		if err != nil {
			return fmt.Errorf("encode bootstrap secret manifest: %w", err)
		}
		if sIdx := secretManifestIndex(objs, secret.Name); sIdx >= 0 {
			if err := unstructured.SetNestedField(objs[sIdx].Object, encodedKubeconfig, "data", "kubeconfig"); err != nil {
				return fmt.Errorf("update target Secret: %w", err)
			}
			secretRaw, err = json.Marshal(objs[sIdx].Object)
			if err != nil {
				return fmt.Errorf("encode existing target Secret: %w", err)
			}
			work.Spec.Workload.Manifests[sIdx].Raw = secretRaw
		} else {
			work.Spec.Workload.Manifests = append(work.Spec.Workload.Manifests, workv1.Manifest{})
			work.Spec.Workload.Manifests[len(work.Spec.Workload.Manifests)-1].Raw = secretRaw
		}

		// Provide the current-hub credential the MultipleHubs strategy expects, so the
		// klusterlet can fall back to the target hub once the source hub stops
		// accepting the spoke. Copy the source credential rather than inventing one.
		currentHubObj := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]interface{}{
				"name":      currentHubBootstrapKubeconfigName,
				"namespace": klusterletAgentNamespace,
			},
			"type": "Opaque",
			"data": map[string]interface{}{
				"kubeconfig": currentHubKubeconfig,
			},
		}}
		currentHubRaw, err := json.Marshal(currentHubObj.Object)
		if err != nil {
			return fmt.Errorf("encode current-hub bootstrap secret manifest: %w", err)
		}
		if sIdx := secretManifestIndex(objs, currentHubBootstrapKubeconfigName); sIdx >= 0 {
			work.Spec.Workload.Manifests[sIdx].Raw = currentHubRaw
		} else {
			work.Spec.Workload.Manifests = append(work.Spec.Workload.Manifests, workv1.Manifest{})
			work.Spec.Workload.Manifests[len(work.Spec.Workload.Manifests)-1].Raw = currentHubRaw
		}

		// Update Klusterlet registrationConfiguration with MultipleHubs + LocalSecrets.
		if err := applyMigrationRegistrationConfig(klObj, secret.Name); err != nil {
			return err
		}
		klRaw, err := json.Marshal(klObj.Object)
		if err != nil {
			return fmt.Errorf("encode Klusterlet manifest: %w", err)
		}
		work.Spec.Workload.Manifests[klIdx].Raw = klRaw

		if err := apiClient.Update(ctx, work); err != nil {
			return err
		}
		result = work.DeepCopy()
		return nil
	})
	return result, klusterletName, err
}

func applyMigrationRegistrationConfig(klObj *unstructured.Unstructured, bootstrapSecretName string) error {
	reg, _, err := unstructured.NestedMap(klObj.Object, "spec", "registrationConfiguration")
	if err != nil {
		return fmt.Errorf("read registrationConfiguration: %w", err)
	}
	if reg == nil {
		reg = map[string]interface{}{}
	}

	// Ensure MultipleHubs feature gate is enabled.
	gates, _, err := unstructured.NestedSlice(reg, "featureGates")
	if err != nil {
		return fmt.Errorf("read registrationConfiguration.featureGates: %w", err)
	}
	updatedGate := false
	for i, g := range gates {
		if m, ok := g.(map[string]interface{}); ok && m["feature"] == "MultipleHubs" {
			m["mode"] = "Enable"
			gates[i] = m
			updatedGate = true
		}
	}
	if !updatedGate {
		gates = append(gates, map[string]interface{}{
			"feature": "MultipleHubs",
			"mode":    "Enable",
		})
	}
	reg["featureGates"] = gates

	// Ensure bootstrapKubeConfigs uses LocalSecrets referencing bootstrapSecretName.
	bk, _, err := unstructured.NestedMap(reg, "bootstrapKubeConfigs")
	if err != nil {
		return fmt.Errorf("read bootstrapKubeConfigs: %w", err)
	}
	if bk == nil {
		bk = map[string]interface{}{}
	}
	bk["type"] = "LocalSecrets"
	lsc, _, err := unstructured.NestedMap(bk, "localSecretsConfig")
	if err != nil {
		return fmt.Errorf("read localSecretsConfig: %w", err)
	}
	if lsc == nil {
		lsc = map[string]interface{}{}
	}
	refs, _, err := unstructured.NestedSlice(lsc, "kubeConfigSecrets")
	if err != nil {
		return fmt.Errorf("read kubeConfigSecrets: %w", err)
	}
	ordered := []interface{}{map[string]interface{}{"name": bootstrapSecretName}}
	for _, ref := range refs {
		m, ok := ref.(map[string]interface{})
		if !ok {
			return fmt.Errorf("invalid kubeConfigSecrets entry: expected an object")
		}
		if m["name"] != bootstrapSecretName && m["name"] != currentHubBootstrapKubeconfigName {
			ordered = append(ordered, ref)
		}
	}
	lsc["kubeConfigSecrets"] = append(ordered, map[string]interface{}{"name": currentHubBootstrapKubeconfigName})
	bk["localSecretsConfig"] = lsc
	reg["bootstrapKubeConfigs"] = bk

	return unstructured.SetNestedMap(klObj.Object, reg, "spec", "registrationConfiguration")
}

// requestMigrationWindow writes the exact "true" opt-in and the JSON request
// bound to the prepared work's UID and payload SHA-256 onto the ManagedCluster.
func (s *MigrationSourceSyncer) requestMigrationWindow(
	ctx context.Context, cluster, encodedRequest string,
) error {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return err
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		mc := &clusterv1.ManagedCluster{}
		if err := apiClient.Get(ctx, types.NamespacedName{Name: cluster}, mc); err != nil {
			return err
		}
		if mc.Annotations == nil {
			mc.Annotations = map[string]string{}
		}
		mc.Annotations[migrationWindowOptIn] = "true"
		mc.Annotations[migrationWindowRequest] = encodedRequest
		return apiClient.Update(ctx, mc)
	})
}

// waitForMigrationWindowActive waits until the installed import controller
// acknowledges the exact request on the work and unlocks the target Secret and Klusterlet.
// An ACM version number alone is not treated as proof of controller support.
func (s *MigrationSourceSyncer) waitForMigrationWindowActive(
	ctx context.Context, cluster, encodedRequest, bootstrapSecret, klusterletName string,
) error {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return err
	}
	timeout := windowAckTimeout
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < timeout {
			timeout = rem
		}
	}
	err = wait.PollUntilContextTimeout(ctx, 250*time.Millisecond, timeout, true, func(ctx context.Context) (bool, error) {
		work := &workv1.ManifestWork{}
		if err := apiClient.Get(ctx, sourceWorkKey(cluster), work); err != nil {
			return false, fmt.Errorf("read klusterlet work %s: %w", cluster, err)
		}
		if work.Annotations[migrationWindowActive] != encodedRequest {
			return false, nil
		}
		return sourceWorkTargetsWritable(work, bootstrapSecret, klusterletName), nil
	})
	if err != nil {
		return fmt.Errorf("import controller did not acknowledge scoped migration window for cluster %s: %w", cluster, err)
	}
	return nil
}

func (s *MigrationSourceSyncer) checkMigrationSourceWorkApplied(
	ctx context.Context, apiClient client.Client, cluster string, event *migration.MigrationSourceBundle, secret *corev1.Secret,
) (int64, bool, error) {
	work := &workv1.ManifestWork{}
	if err := apiClient.Get(ctx, sourceWorkKey(cluster), work); err != nil {
		return 0, false, fmt.Errorf("read klusterlet work: %w", err)
	}
	if !work.DeletionTimestamp.IsZero() {
		return 0, false, fmt.Errorf("klusterlet work is deleting")
	}

	// Idempotent retry path: if this migration already recorded Applied and the window
	// is closed and ReadOnly, accept without requiring an open window.
	if appliedGen, ok := sourceWorkAppliedGeneration(work, event.MigrationId); ok {
		applied := meta.FindStatusCondition(work.Status.Conditions, workv1.WorkApplied)
		closed := work.Annotations[migrationWindowClosed]
		req, ok := parseMigrationWorkRequest(closed)
		digest, err := workloadDigest(work)
		if err != nil {
			return 0, false, err
		}
		if ok && closed == work.Annotations[appliedRequestKey] && req.MigrationID == event.MigrationId && req.WorkUID == string(work.UID) && req.PayloadSHA256 == digest && applied != nil && applied.Status == metav1.ConditionTrue && applied.ObservedGeneration >= appliedGen &&
			work.Annotations[migrationWindowActive] == "" && sourceWorkAllReadOnly(work) {
			return appliedGen, true, nil
		}
	}

	// Verify controller still acknowledges the active request for this work + payload.
	activeRaw := work.Annotations[migrationWindowActive]
	if activeRaw == "" {
		return 0, false, fmt.Errorf("migration window is not active on klusterlet work")
	}
	var req migrationWorkRequest
	if err := json.Unmarshal([]byte(activeRaw), &req); err != nil {
		return 0, false, fmt.Errorf("decode active migration request: %w", err)
	}
	if req.MigrationID != event.MigrationId || req.WorkUID != string(work.UID) {
		return 0, false, fmt.Errorf("active migration request does not match migration or work UID")
	}
	payload, err := json.Marshal(work.Spec.Workload)
	if err != nil || req.PayloadSHA256 != fmt.Sprintf("%x", sha256.Sum256(payload)) {
		return 0, false, fmt.Errorf("klusterlet work payload changed during migration window")
	}
	objs, klIdx, err := decodeSourceWork(work)
	if err != nil {
		return 0, false, err
	}
	sIdx := secretManifestIndex(objs, secret.Name)
	if sIdx < 0 {
		return 0, false, fmt.Errorf("bootstrap secret %s missing from klusterlet work", secret.Name)
	}
	b64, _, _ := unstructured.NestedString(objs[sIdx].Object, "data", "kubeconfig")
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || subtle.ConstantTimeCompare(decoded, secret.Data["kubeconfig"]) != 1 {
		return 0, false, fmt.Errorf("bootstrap secret kubeconfig in klusterlet work does not match target")
	}
	if !sourceWorkTargetsWritable(work, secret.Name, objs[klIdx].GetName()) {
		return 0, false, fmt.Errorf("target resources are not writable in klusterlet work")
	}
	applied := meta.FindStatusCondition(work.Status.Conditions, workv1.WorkApplied)
	if work.Generation < 1 || applied == nil || applied.Status != metav1.ConditionTrue || applied.ObservedGeneration != work.Generation {
		return 0, false, fmt.Errorf("klusterlet work has not applied generation %d", work.Generation)
	}
	return work.Generation, false, nil
}

// waitForMigrationSourceWorksApplied blocks cutover until every source work has
// Applied=True for the migration payload, within a batch-scaled cutover budget.
func (s *MigrationSourceSyncer) waitForMigrationSourceWorksApplied(
	ctx context.Context, event *migration.MigrationSourceBundle,
) (map[string]int64, map[string]bool, error) {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return nil, nil, err
	}
	budget, err := sourceWorkPollBudget(ctx, len(event.ManagedClusters))
	if err != nil {
		return nil, nil, err
	}
	appliedGens := map[string]int64{}
	alreadyClosed := map[string]bool{}
	secretKey := types.NamespacedName{
		Namespace: "multicluster-engine",
		Name:      bootstrapSecretNamePrefix + event.ToHub,
	}
	if event.BootstrapSecret != nil && event.BootstrapSecret.Name != "" {
		secretKey.Name = event.BootstrapSecret.Name
		if event.BootstrapSecret.Namespace != "" {
			secretKey.Namespace = event.BootstrapSecret.Namespace
		}
	}

	err = wait.PollUntilContextTimeout(ctx, 250*time.Millisecond, budget, true, func(ctx context.Context) (bool, error) {
		s.clusterErrors = map[string]string{}
		secret := &corev1.Secret{}
		if err := apiClient.Get(ctx, secretKey, secret); err != nil {
			for _, cluster := range event.ManagedClusters {
				s.clusterErrors[cluster] = fmt.Sprintf("target bootstrap Secret %s unavailable: %v", secretKey, err)
			}
			return false, nil
		}
		for _, cluster := range event.ManagedClusters {
			gen, closed, checkErr := s.checkMigrationSourceWorkApplied(ctx, apiClient, cluster, event, secret)
			if checkErr != nil {
				s.clusterErrors[cluster] = checkErr.Error()
				continue
			}
			appliedGens[cluster] = gen
			alreadyClosed[cluster] = closed
		}
		return len(s.clusterErrors) == 0, nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("source work pre-cutover gate failed for clusters %v: %w", s.clusterErrors, err)
	}
	return appliedGens, alreadyClosed, nil
}

func (s *MigrationSourceSyncer) recordMigrationSourceWorksApplied(
	ctx context.Context, event *migration.MigrationSourceBundle, appliedGens map[string]int64,
) error {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return err
	}
	for _, cluster := range event.ManagedClusters {
		want := sourceWorkAppliedValue(event.MigrationId, appliedGens[cluster])
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			work := &workv1.ManifestWork{}
			if err := apiClient.Get(ctx, sourceWorkKey(cluster), work); err != nil {
				return err
			}
			if work.Annotations == nil {
				work.Annotations = map[string]string{}
			}
			if work.Annotations[migrationWorkAppliedAnnotation] == want {
				return nil
			}
			raw := work.Annotations[migrationWindowActive]
			req, ok := parseMigrationWorkRequest(raw)
			digest, err := workloadDigest(work)
			if err != nil {
				return err
			}
			if !ok || req.MigrationID != event.MigrationId || req.WorkUID != string(work.UID) || req.PayloadSHA256 != digest || work.Generation != appliedGens[cluster] {
				return fmt.Errorf("work changed since Applied observation")
			}
			work.Annotations[appliedRequestKey] = raw
			work.Annotations[migrationWorkAppliedAnnotation] = want
			return apiClient.Update(ctx, work)
		}); err != nil {
			return fmt.Errorf("record applied generation for cluster %s: %w", cluster, err)
		}
	}
	return nil
}

// closeMigrationWindows removes opt-in while retaining migration-work-request until
// the import controller acknowledges closure and restores ReadOnly, then removes the request.
func (s *MigrationSourceSyncer) closeMigrationWindows(
	ctx context.Context, clusters []string, alreadyClosed map[string]bool, migrationID, rollbackRequest string,
) error {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return err
	}
	expectedReq := map[string]string{}
	for _, cluster := range clusters {
		req := rollbackRequest
		if req == "" {
			work := &workv1.ManifestWork{}
			if err := apiClient.Get(ctx, sourceWorkKey(cluster), work); err != nil {
				return err
			}
			req = work.Annotations[appliedRequestKey]
		}
		if !ownedByMigration(req, migrationID) {
			return fmt.Errorf("unowned closure request for %s", cluster)
		}
		expectedReq[cluster] = req
		if alreadyClosed[cluster] {
			continue
		}
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			mc := &clusterv1.ManagedCluster{}
			if err := apiClient.Get(ctx, types.NamespacedName{Name: cluster}, mc); err != nil {
				return err
			}
			if mc.Annotations[migrationWindowRequest] != req {
				return fmt.Errorf("migration request changed on %s", cluster)
			}
			delete(mc.Annotations, migrationWindowOptIn)
			return apiClient.Update(ctx, mc)
		}); err != nil {
			return fmt.Errorf("remove migration opt-in for cluster %s: %w", cluster, err)
		}
	}

	timeout := windowCloseTimeout
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < timeout {
			timeout = rem
		}
	}
	for _, cluster := range clusters {
		if alreadyClosed[cluster] {
			// Still clean any lingering window annotations left by a prior crash/retry
			// after the work was already closed and ReadOnly.
			if err := s.cleanMigrationWindowAnnotations(ctx, apiClient, cluster, expectedReq[cluster]); err != nil {
				return fmt.Errorf("clean migration window annotations for cluster %s: %w", cluster, err)
			}
			continue
		}
		req := expectedReq[cluster]
		if err := wait.PollUntilContextTimeout(ctx, 250*time.Millisecond, timeout, true, func(ctx context.Context) (bool, error) {
			work := &workv1.ManifestWork{}
			if err := apiClient.Get(ctx, sourceWorkKey(cluster), work); err != nil {
				return false, fmt.Errorf("read klusterlet work %s during closure: %w", cluster, err)
			}
			if work.Annotations[migrationWindowActive] != "" {
				return false, nil
			}
			if req != "" && work.Annotations[migrationWindowClosed] != req {
				return false, nil
			}
			return sourceWorkAllReadOnly(work), nil
		}); err != nil {
			return fmt.Errorf("failed while waiting for ReadOnly closure on cluster %s: %w", cluster, err)
		}
		// Closure acknowledged and ReadOnly restored: safe to remove the request annotation.
		if err := s.cleanMigrationWindowAnnotations(ctx, apiClient, cluster, req); err != nil {
			return fmt.Errorf("clean migration request annotation for cluster %s: %w", cluster, err)
		}
	}
	return nil
}

func (s *MigrationSourceSyncer) cleanMigrationWindowAnnotations(
	ctx context.Context, apiClient client.Client, cluster, expected string,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		mc := &clusterv1.ManagedCluster{}
		if err := apiClient.Get(ctx, types.NamespacedName{Name: cluster}, mc); err != nil {
			return err
		}
		if mc.Annotations == nil {
			return nil
		}
		_, hasOptIn := mc.Annotations[migrationWindowOptIn]
		_, hasReq := mc.Annotations[migrationWindowRequest]
		if !hasOptIn && !hasReq {
			return nil
		}
		if mc.Annotations[migrationWindowRequest] != expected || hasOptIn {
			return fmt.Errorf("replacement migration request on %s", cluster)
		}
		delete(mc.Annotations, migrationWindowOptIn)
		delete(mc.Annotations, migrationWindowRequest)
		return apiClient.Update(ctx, mc)
	})
}

// restoreMigrationSourceWork closes any active migration window first so the
// controller cleanly restores ReadOnly, then restores the recorded baseline on
// the source klusterlet ManifestWork before rollback drops disable-auto-import.
func (s *MigrationSourceSyncer) restoreMigrationSourceWork(
	ctx context.Context, cluster string, event *migration.MigrationSourceBundle,
) error {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return err
	}
	existing := &workv1.ManifestWork{}
	if err := apiClient.Get(ctx, sourceWorkKey(cluster), existing); err != nil {
		if apierrors.IsNotFound(err) || runtime.IsNotRegisteredError(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	if active := existing.Annotations[migrationWindowActive]; active != "" {
		var base sourceWorkBaseline
		if json.Unmarshal([]byte(existing.Annotations[migrationWorkBaselineAnnotation]), &base) != nil || base.MigrationID != event.MigrationId || !ownedByMigration(active, event.MigrationId) {
			return fmt.Errorf("foreign or missing rollback ownership on %s", cluster)
		}
		if err := s.closeMigrationWindows(ctx, []string{cluster}, map[string]bool{}, event.MigrationId, active); err != nil {
			return fmt.Errorf("close active migration window before restoring cluster %s: %w", cluster, err)
		}
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		work := &workv1.ManifestWork{}
		if err := apiClient.Get(ctx, sourceWorkKey(cluster), work); err != nil {
			if apierrors.IsNotFound(err) || runtime.IsNotRegisteredError(err) || meta.IsNoMatchError(err) {
				return nil
			}
			return err
		}
		rawBase := work.Annotations[migrationWorkBaselineAnnotation]
		if rawBase == "" {
			return nil
		}
		var base sourceWorkBaseline
		if err := json.Unmarshal([]byte(rawBase), &base); err != nil {
			return fmt.Errorf("decode migration baseline for cluster %s: %w", cluster, err)
		}
		if base.MigrationID != event.MigrationId || work.UID != existing.UID || work.Annotations[migrationWindowActive] != "" {
			return fmt.Errorf("rollback ownership changed on %s", cluster)
		}

		objs, klIdx, err := decodeSourceWork(work)
		if err != nil {
			return err
		}
		klObj := objs[klIdx]
		// Validate the live nested types on a copy before replacing fields or consuming the baseline.
		if err := applyMigrationRegistrationConfig(klObj.DeepCopy(), base.BootstrapSecretName); err != nil {
			return fmt.Errorf("validate registration before restoration: %w", err)
		}
		if reg, _, err := unstructured.NestedMap(klObj.Object, "spec", "registrationConfiguration"); err != nil {
			return fmt.Errorf("restore registrationConfiguration: %w", err)
		} else {
			if reg == nil {
				reg = map[string]interface{}{}
			}
			if err := restoreRawField(reg, "featureGates", base.FeatureGates); err != nil {
				return err
			}
			if err := restoreRawField(reg, "bootstrapKubeConfigs", base.BootstrapKubeConfig); err != nil {
				return err
			}
			if len(reg) == 0 {
				unstructured.RemoveNestedField(klObj.Object, "spec", "registrationConfiguration")
			} else if err := unstructured.SetNestedMap(klObj.Object, reg, "spec", "registrationConfiguration"); err != nil {
				return err
			}
		}
		klRaw, err := json.Marshal(klObj.Object)
		if err != nil {
			return err
		}
		work.Spec.Workload.Manifests[klIdx].Raw = klRaw

		// Drop the current-hub credential when this migration is the one that added it.
		if base.AddedCurrentHub {
			if sIdx := secretManifestIndex(objs, currentHubBootstrapKubeconfigName); sIdx >= 0 && sIdx < len(work.Spec.Workload.Manifests) {
				work.Spec.Workload.Manifests = append(
					work.Spec.Workload.Manifests[:sIdx],
					work.Spec.Workload.Manifests[sIdx+1:]...,
				)
			}
		}

		// Restore or remove the target bootstrap Secret manifest.
		if base.BootstrapSecretName != "" {
			if sIdx := secretManifestIndex(objs, base.BootstrapSecretName); sIdx >= 0 {
				if base.SecretExisted {
					if base.KubeconfigAbsent {
						unstructured.RemoveNestedField(objs[sIdx].Object, "data", "kubeconfig")
					} else if err := unstructured.SetNestedField(objs[sIdx].Object, base.OriginalKubeconfig, "data", "kubeconfig"); err != nil {
						return fmt.Errorf("restore target Secret: %w", err)
					}
					raw, err := json.Marshal(objs[sIdx].Object)
					if err != nil {
						return err
					}
					work.Spec.Workload.Manifests[sIdx].Raw = raw
				} else {
					work.Spec.Workload.Manifests = append(
						work.Spec.Workload.Manifests[:sIdx],
						work.Spec.Workload.Manifests[sIdx+1:]...,
					)
				}
			}
		}

		delete(work.Annotations, migrationWorkBaselineAnnotation)
		delete(work.Annotations, migrationWorkAppliedAnnotation)
		delete(work.Annotations, appliedRequestKey)
		return apiClient.Update(ctx, work)
	})
}

func restoreRawField(registration map[string]interface{}, field string, raw json.RawMessage) error {
	if len(raw) == 0 {
		delete(registration, field)
		return nil
	}
	var val interface{}
	if err := json.Unmarshal(raw, &val); err != nil {
		return fmt.Errorf("restore %s: %w", field, err)
	}
	registration[field] = val
	return nil
}
