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
	windowAckPerCluster      = 2 * time.Second
	maxWindowAckTimeout      = 3 * time.Minute
	windowCloseTimeout       = 60 * time.Second

	// sourceWorkPollPeriod paces the Applied gate. Each round reads one Secret and one
	// ManifestWork per cluster, so a short period multiplies API load with batch size.
	sourceWorkPollPeriod = time.Second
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
	// OriginalCurrentHub keeps a pre-existing current-hub Secret manifest verbatim,
	// so rollback restores its kubeconfig, labels, annotations and extra data.
	OriginalCurrentHub json.RawMessage `json:"originalCurrentHub,omitempty"`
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

// knownACMVersion reports whether an MCH status version can select a migration path.
func knownACMVersion(version string) bool {
	_, _, ok := acmReleaseVersion(version)
	return ok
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

// windowAckBudget scales the shared acknowledgement wait with batch size, as
// sourceWorkPollBudget does for the Applied wait, so a briefly backlogged import
// controller queue does not fail an otherwise healthy large batch.
func windowAckBudget(clusterCount int) time.Duration {
	if clusterCount < 1 {
		clusterCount = 1
	}
	budget := windowAckTimeout + time.Duration(clusterCount)*windowAckPerCluster
	if budget > maxWindowAckTimeout {
		budget = maxWindowAckTimeout
	}
	return budget
}

// pollTimeout bounds a poll by the context deadline, falling back to def without one.
func pollTimeout(ctx context.Context, def time.Duration) time.Duration {
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 {
			return rem
		}
		return time.Millisecond
	}
	return def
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
		if id.Group == "" && id.Resource == "secrets" && id.Namespace == klusterletAgentNamespace &&
			id.Name == bootstrapSecret {
			if !writable {
				return false
			}
			secretFound = true
		}
		if id.Group == "operator.open-cluster-management.io" && id.Resource == "klusterlets" && id.Namespace == "" &&
			id.Name == klusterletName {
			if !writable {
				return false
			}
			klusterletFound = true
		}
	}
	return secretFound && klusterletFound
}

// sourceWorkKlusterletLocked reports whether the import controller has stamped the
// Klusterlet manifest ReadOnly, so a staged registration change cannot apply early.
func sourceWorkKlusterletLocked(work *workv1.ManifestWork, klusterletName string) bool {
	for _, cfg := range work.Spec.ManifestConfigs {
		id := cfg.ResourceIdentifier
		if id.Group == "operator.open-cluster-management.io" && id.Resource == "klusterlets" && id.Namespace == "" &&
			id.Name == klusterletName {
			return cfg.UpdateStrategy != nil && cfg.UpdateStrategy.Type == workv1.UpdateStrategyTypeReadOnly
		}
	}
	return false
}

// setSecretReadOnly gives a staged Secret an explicit ReadOnly strategy. An omitted
// strategy defaults to writable, which would let the work agent apply the Secret
// before the import controller acknowledges the window.
func setSecretReadOnly(work *workv1.ManifestWork, name string) {
	id := workv1.ResourceIdentifier{Group: "", Resource: "secrets", Namespace: klusterletAgentNamespace, Name: name}
	readOnly := &workv1.UpdateStrategy{Type: workv1.UpdateStrategyTypeReadOnly}
	for i := range work.Spec.ManifestConfigs {
		if work.Spec.ManifestConfigs[i].ResourceIdentifier == id {
			work.Spec.ManifestConfigs[i].UpdateStrategy = readOnly
			return
		}
	}
	work.Spec.ManifestConfigs = append(
		work.Spec.ManifestConfigs,
		workv1.ManifestConfigOption{ResourceIdentifier: id, UpdateStrategy: readOnly},
	)
}

// dropSecretConfig removes the strategy entry for a Secret that is no longer in the work.
func dropSecretConfig(work *workv1.ManifestWork, name string) {
	id := workv1.ResourceIdentifier{Group: "", Resource: "secrets", Namespace: klusterletAgentNamespace, Name: name}
	kept := work.Spec.ManifestConfigs[:0]
	for _, cfg := range work.Spec.ManifestConfigs {
		if cfg.ResourceIdentifier != id {
			kept = append(kept, cfg)
		}
	}
	work.Spec.ManifestConfigs = kept
}

// staleForeignBaseline reports whether the work carries a baseline left by a different
// migration that already cut over: that migration recorded its Applied generation and
// no window is active. Global Hub runs one migration at a time, so such a baseline
// describes a finished migration and no longer guards a rollback. A foreign baseline
// without an applied record may still be the only copy of the original configuration
// (for example after a failed rollback), so it stays a conflict.
func staleForeignBaseline(work *workv1.ManifestWork, migrationID string) bool {
	raw := work.Annotations[migrationWorkBaselineAnnotation]
	if raw == "" {
		return false
	}
	var base sourceWorkBaseline
	if err := json.Unmarshal([]byte(raw), &base); err != nil || base.MigrationID == "" || base.MigrationID == migrationID {
		return false
	}
	if work.Annotations[migrationWindowActive] != "" {
		return false
	}
	_, applied := sourceWorkAppliedGeneration(work, base.MigrationID)
	return applied
}

// dropMigrationMarkers removes the per-migration bookkeeping from a source work.
func dropMigrationMarkers(work *workv1.ManifestWork) {
	delete(work.Annotations, migrationWorkBaselineAnnotation)
	delete(work.Annotations, migrationWorkAppliedAnnotation)
	delete(work.Annotations, appliedRequestKey)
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
		// A window request left by another migration is never replaced (see
		// requestMigrationWindow); reject it here, before anything is staged.
		mc := &clusterv1.ManagedCluster{}
		if err := apiClient.Get(ctx, types.NamespacedName{Name: cluster}, mc); err != nil {
			errs = append(errs, fmt.Sprintf("%s: read managed cluster: %v", cluster, err))
			continue
		}
		if req := mc.Annotations[migrationWindowRequest]; req != "" && !ownedByMigration(req, event.MigrationId) {
			errs = append(errs, fmt.Sprintf("%s: foreign migration request", cluster))
			continue
		}
		if rawBase := work.Annotations[migrationWorkBaselineAnnotation]; rawBase != "" &&
			!staleForeignBaseline(work, event.MigrationId) {
			var base sourceWorkBaseline
			if err := json.Unmarshal([]byte(rawBase), &base); err != nil ||
				(base.MigrationID != "" && base.MigrationID != event.MigrationId) {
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
		// A finished migration's markers describe a configuration that has since been
		// superseded; replace them with this migration's baseline.
		if staleForeignBaseline(work, event.MigrationId) {
			dropMigrationMarkers(work)
		}
		if err := recordSourceWorkBaseline(work, objs, klObj, event.MigrationId, secret); err != nil {
			return err
		}
		if err := upsertTargetSecretManifest(work, objs, secret); err != nil {
			return err
		}
		if err := upsertCurrentHubSecretManifest(work, objs, currentHubKubeconfig); err != nil {
			return err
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

// recordSourceWorkBaseline captures the source configuration once per migration so
// retries never overwrite the original source config.
func recordSourceWorkBaseline(
	work *workv1.ManifestWork, objs []*unstructured.Unstructured, klObj *unstructured.Unstructured,
	migrationID string, secret *corev1.Secret,
) error {
	if work.Annotations[migrationWorkBaselineAnnotation] != "" {
		return nil
	}
	base := sourceWorkBaseline{
		MigrationID:         migrationID,
		BootstrapSecretName: secret.Name,
	}
	if cIdx := secretManifestIndex(objs, currentHubBootstrapKubeconfigName); cIdx < 0 {
		base.AddedCurrentHub = true
	} else {
		base.OriginalCurrentHub = append(json.RawMessage(nil), work.Spec.Workload.Manifests[cIdx].Raw...)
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
	return nil
}

// upsertTargetSecretManifest writes the target bootstrap Secret into the work and
// marks it ReadOnly; the import controller unlocks this exact identifier when it
// opens the window.
func upsertTargetSecretManifest(
	work *workv1.ManifestWork,
	objs []*unstructured.Unstructured,
	secret *corev1.Secret,
) error {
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
	setSecretReadOnly(work, secret.Name)
	return nil
}

// upsertCurrentHubSecretManifest writes the source credential as the current-hub
// bootstrap Secret.
func upsertCurrentHubSecretManifest(
	work *workv1.ManifestWork, objs []*unstructured.Unstructured, currentHubKubeconfig string,
) error {
	// Provide the current-hub credential the MultipleHubs strategy expects, so the
	// klusterlet can fall back to the target hub once the source hub stops
	// accepting the spoke. Copy the source credential rather than inventing one.
	// No explicit strategy is set here: the import controller's window unlocks only
	// the target Secret and the Klusterlet, so a ReadOnly entry would stop this
	// Secret from ever being created. Its content is the spoke's existing
	// source-hub credential, so applying it early grants nothing new.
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
	return nil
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
// A request left by a different migration is never replaced: it may belong to a
// run that crashed before recording its mode, and overwriting it would orphan that
// run's window.
func (s *MigrationSourceSyncer) requestMigrationWindow(
	ctx context.Context, cluster, migrationID, encodedRequest string,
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
		if existing := mc.Annotations[migrationWindowRequest]; existing != "" && !ownedByMigration(existing, migrationID) {
			return fmt.Errorf("foreign migration request on %s", cluster)
		}
		mc.Annotations[migrationWindowOptIn] = "true"
		mc.Annotations[migrationWindowRequest] = encodedRequest
		return apiClient.Update(ctx, mc)
	})
}

// waitForSourceWorkLocked waits until the import controller has stamped the Klusterlet
// manifest ReadOnly after disable-auto-import, so the staged registration change cannot
// apply before the window is acknowledged. It returns the Klusterlet manifest name.
func (s *MigrationSourceSyncer) waitForSourceWorkLocked(ctx context.Context, cluster string) (string, error) {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return "", err
	}
	klusterletName := ""
	err = wait.PollUntilContextTimeout(ctx, 250*time.Millisecond, pollTimeout(ctx, windowAckTimeout), true,
		func(ctx context.Context) (bool, error) {
			work := &workv1.ManifestWork{}
			if err := apiClient.Get(ctx, sourceWorkKey(cluster), work); err != nil {
				return false, fmt.Errorf("read klusterlet work %s: %w", cluster, err)
			}
			objs, klIdx, err := decodeSourceWork(work)
			if err != nil {
				return false, err
			}
			klusterletName = objs[klIdx].GetName()
			return sourceWorkKlusterletLocked(work, klusterletName), nil
		})
	if err != nil {
		return "", fmt.Errorf(
			"import controller did not set the Klusterlet in work %s ReadOnly under disable-auto-import: %w",
			cluster,
			err,
		)
	}
	return klusterletName, nil
}

// waitForMigrationWindowActive waits until the installed import controller
// acknowledges the exact request on the work and unlocks the target Secret and Klusterlet.
// An ACM version number alone is not treated as proof of controller support.
// The caller's context deadline is the budget; without one the wait uses windowAckTimeout.
func (s *MigrationSourceSyncer) waitForMigrationWindowActive(
	ctx context.Context, cluster, encodedRequest, bootstrapSecret, klusterletName string,
) error {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return err
	}
	err = wait.PollUntilContextTimeout(ctx, 250*time.Millisecond, pollTimeout(ctx, windowAckTimeout), true,
		func(ctx context.Context) (bool, error) {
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

// renewMigrationWindow re-issues this migration's request with a later expiresAt,
// bound to the same work UID and payload digest. The scoped window is opened during
// Initializing, but the Applied gate runs in Registering after Deploying, so the
// first request can expire before the gate needs it. It returns the request now on
// the ManagedCluster, or "" when the work already recorded its Applied generation
// and needs no open window.
func (s *MigrationSourceSyncer) renewMigrationWindow(
	ctx context.Context, apiClient client.Client, cluster, migrationID string, deadline, now time.Time,
) (string, error) {
	work := &workv1.ManifestWork{}
	if err := apiClient.Get(ctx, sourceWorkKey(cluster), work); err != nil {
		return "", fmt.Errorf("read klusterlet work %s: %w", cluster, err)
	}
	if _, ok := sourceWorkAppliedGeneration(work, migrationID); ok {
		return "", nil
	}
	mc := &clusterv1.ManagedCluster{}
	if err := apiClient.Get(ctx, types.NamespacedName{Name: cluster}, mc); err != nil {
		return "", err
	}
	raw := mc.Annotations[migrationWindowRequest]
	if mc.Annotations[migrationWindowOptIn] != "true" || raw == "" {
		return "", fmt.Errorf("scoped migration window is no longer requested on %s", cluster)
	}
	if !ownedByMigration(raw, migrationID) {
		return "", fmt.Errorf("foreign migration request on %s", cluster)
	}
	current, _ := parseMigrationWorkRequest(raw)
	renewed, err := newMigrationWindowRequest(work, migrationID, current.BootstrapSecret, deadline, now)
	if err != nil {
		return "", fmt.Errorf("renew migration window for %s: %w", cluster, err)
	}
	next, _ := parseMigrationWorkRequest(renewed)
	if next.WorkUID != current.WorkUID || next.PayloadSHA256 != current.PayloadSHA256 {
		return "", fmt.Errorf("klusterlet work payload changed during migration window on %s", cluster)
	}
	oldExpiry, _ := requestExpiresAt(raw)
	newExpiry, _ := requestExpiresAt(renewed)
	if !newExpiry.After(oldExpiry) {
		return raw, nil
	}
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &clusterv1.ManagedCluster{}
		if err := apiClient.Get(ctx, types.NamespacedName{Name: cluster}, latest); err != nil {
			return err
		}
		if latest.Annotations[migrationWindowRequest] != raw || latest.Annotations[migrationWindowOptIn] != "true" {
			return fmt.Errorf("migration request changed on %s", cluster)
		}
		latest.Annotations[migrationWindowRequest] = renewed
		return apiClient.Update(ctx, latest)
	}); err != nil {
		return "", fmt.Errorf("renew migration window for %s: %w", cluster, err)
	}
	log.Infof("renewed migration window for cluster %s until %s", cluster, newExpiry.Format(time.RFC3339))
	return renewed, nil
}

// renewMigrationWindows extends every open window of the batch to the Registering
// deadline (capped at 30m by newMigrationWindowRequest) and waits for the import
// controller to acknowledge each renewed request. It returns the request now in
// force per cluster; clusters past their Applied record are omitted.
func (s *MigrationSourceSyncer) renewMigrationWindows(
	ctx context.Context, event *migration.MigrationSourceBundle,
) (map[string]string, error) {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	deadline := now.Add(remainingExpireTime(expireTimeFromContext(ctx)))
	requests := map[string]string{}
	for _, cluster := range event.ManagedClusters {
		renewed, err := s.renewMigrationWindow(ctx, apiClient, cluster, event.MigrationId, deadline, now)
		if err != nil {
			return nil, err
		}
		if renewed != "" {
			requests[cluster] = renewed
		}
	}
	if len(requests) == 0 {
		return requests, nil
	}
	ackCtx, cancel := context.WithTimeout(ctx, windowAckBudget(len(requests)))
	defer cancel()
	for _, cluster := range event.ManagedClusters {
		raw, ok := requests[cluster]
		if !ok {
			continue
		}
		work := &workv1.ManifestWork{}
		if err := apiClient.Get(ackCtx, sourceWorkKey(cluster), work); err != nil {
			return nil, fmt.Errorf("read klusterlet work %s: %w", cluster, err)
		}
		objs, klIdx, err := decodeSourceWork(work)
		if err != nil {
			return nil, err
		}
		req, _ := parseMigrationWorkRequest(raw)
		if err := s.waitForMigrationWindowActive(
			ackCtx, cluster, raw, req.BootstrapSecret, objs[klIdx].GetName(),
		); err != nil {
			return nil, err
		}
	}
	return requests, nil
}

// checkMigrationSourceWorkApplied verifies one cluster for the pre-cutover gate.
// When expectedActive is set, the import controller must have acknowledged that
// exact request, so a just-renewed window is not confused with its predecessor.
func (s *MigrationSourceSyncer) checkMigrationSourceWorkApplied(
	ctx context.Context, apiClient client.Client, cluster string, event *migration.MigrationSourceBundle,
	secret *corev1.Secret, expectedActive string,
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
		closed := work.Annotations[migrationWindowClosed]
		matches, err := requestMatchesWork(closed, event.MigrationId, work)
		if err != nil {
			return 0, false, err
		}
		if matches && closed == work.Annotations[appliedRequestKey] && sourceWorkClosedAt(work, appliedGen) {
			return appliedGen, true, nil
		}
	}

	// Verify controller still acknowledges the active request for this work + payload.
	activeRaw := work.Annotations[migrationWindowActive]
	if activeRaw == "" {
		return 0, false, fmt.Errorf("migration window is not active on klusterlet work")
	}
	if expectedActive != "" && activeRaw != expectedActive {
		return 0, false, fmt.Errorf("import controller has not acknowledged the renewed migration window")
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
	if !sourceWorkAppliedCurrentGeneration(work) {
		return 0, false, fmt.Errorf("klusterlet work has not applied generation %d", work.Generation)
	}
	return work.Generation, false, nil
}

// requestMatchesWork reports whether raw is a request of this migration for the
// work's current UID and payload.
func requestMatchesWork(raw, migrationID string, work *workv1.ManifestWork) (bool, error) {
	digest, err := workloadDigest(work)
	if err != nil {
		return false, err
	}
	req, ok := parseMigrationWorkRequest(raw)
	return ok && req.MigrationID == migrationID && req.WorkUID == string(work.UID) &&
		req.PayloadSHA256 == digest, nil
}

// sourceWorkClosedAt reports whether the work applied at least appliedGen, has no
// active window and is fully ReadOnly again.
func sourceWorkClosedAt(work *workv1.ManifestWork, appliedGen int64) bool {
	applied := meta.FindStatusCondition(work.Status.Conditions, workv1.WorkApplied)
	return applied != nil && applied.Status == metav1.ConditionTrue &&
		applied.ObservedGeneration >= appliedGen &&
		work.Annotations[migrationWindowActive] == "" && sourceWorkAllReadOnly(work)
}

// sourceWorkAppliedCurrentGeneration reports whether the work agent applied the
// work's current generation.
func sourceWorkAppliedCurrentGeneration(work *workv1.ManifestWork) bool {
	applied := meta.FindStatusCondition(work.Status.Conditions, workv1.WorkApplied)
	return work.Generation >= 1 && applied != nil && applied.Status == metav1.ConditionTrue &&
		applied.ObservedGeneration == work.Generation
}

// waitForMigrationSourceWorksApplied blocks cutover until every source work has
// Applied=True for the migration payload, within a batch-scaled cutover budget.
// requests holds the window request in force per cluster (from renewMigrationWindows);
// a window that nears expiry during the wait is renewed in place.
//
// Each cluster keeps its last error until it passes, and every change of that error
// is logged, so a failure report shows what blocked the cluster rather than only the
// final poll round.
func (s *MigrationSourceSyncer) waitForMigrationSourceWorksApplied(
	ctx context.Context, event *migration.MigrationSourceBundle, requests map[string]string,
) (map[string]int64, map[string]bool, error) {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return nil, nil, err
	}
	budget, err := sourceWorkPollBudget(ctx, len(event.ManagedClusters))
	if err != nil {
		return nil, nil, err
	}
	// Start each gate with a clean slate: the syncer is long-lived and may still
	// hold errors from an earlier stage, migration or cluster that is not in this
	// batch. Errors accumulate within this call as clusters fail and are cleared
	// only for the clusters that pass.
	s.clusterErrors = map[string]string{}
	if requests == nil {
		requests = map[string]string{}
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
	setErr := func(cluster, msg string) {
		if s.clusterErrors[cluster] != msg {
			log.Warnf("migration %s: source work gate for cluster %s: %s", event.MigrationId, cluster, msg)
			s.clusterErrors[cluster] = msg
		}
	}
	deadline := time.Now().UTC().Add(remainingExpireTime(expireTimeFromContext(ctx)))

	err = wait.PollUntilContextTimeout(ctx, sourceWorkPollPeriod, budget, true, func(ctx context.Context) (bool, error) {
		secret := &corev1.Secret{}
		if err := apiClient.Get(ctx, secretKey, secret); err != nil {
			for _, cluster := range event.ManagedClusters {
				setErr(cluster, fmt.Sprintf("target bootstrap Secret %s unavailable: %v", secretKey, err))
			}
			return false, nil
		}
		failed := 0
		for _, cluster := range event.ManagedClusters {
			if raw := requests[cluster]; raw != "" {
				if exp, ok := requestExpiresAt(raw); ok && time.Until(exp) < windowRenewMargin {
					renewed, renewErr := s.renewMigrationWindow(ctx, apiClient, cluster, event.MigrationId, deadline, time.Now().UTC())
					if renewErr != nil {
						setErr(cluster, renewErr.Error())
						failed++
						continue
					}
					requests[cluster] = renewed
				}
			}
			gen, closed, checkErr := s.checkMigrationSourceWorkApplied(ctx, apiClient, cluster, event, secret, requests[cluster])
			if checkErr != nil {
				setErr(cluster, checkErr.Error())
				failed++
				continue
			}
			delete(s.clusterErrors, cluster)
			appliedGens[cluster] = gen
			alreadyClosed[cluster] = closed
		}
		return failed == 0, nil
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
			matches, err := requestMatchesWork(raw, event.MigrationId, work)
			if err != nil {
				return err
			}
			if !matches || work.Generation != appliedGens[cluster] {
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
		closedReadOnly := func(ctx context.Context) (bool, error) {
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
		}
		if err := wait.PollUntilContextTimeout(ctx, 250*time.Millisecond, timeout, true, closedReadOnly); err != nil {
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
		if json.Unmarshal([]byte(existing.Annotations[migrationWorkBaselineAnnotation]), &base) != nil ||
			base.MigrationID != event.MigrationId ||
			!ownedByMigration(active, event.MigrationId) {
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
		if base.MigrationID != event.MigrationId || work.UID != existing.UID ||
			work.Annotations[migrationWindowActive] != "" {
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
		if err := restoreKlusterletRegistration(klObj, base); err != nil {
			return err
		}
		klRaw, err := json.Marshal(klObj.Object)
		if err != nil {
			return err
		}
		rebuilt, removedTarget, err := rebuildRestoredManifests(work, objs, klIdx, klRaw, base)
		if err != nil {
			return err
		}
		work.Spec.Workload.Manifests = rebuilt
		if removedTarget {
			dropSecretConfig(work, base.BootstrapSecretName)
		}

		dropMigrationMarkers(work)
		return apiClient.Update(ctx, work)
	})
}

// restoreKlusterletRegistration puts the baseline featureGates and
// bootstrapKubeConfigs back on the Klusterlet registrationConfiguration.
func restoreKlusterletRegistration(klObj *unstructured.Unstructured, base sourceWorkBaseline) error {
	reg, _, err := unstructured.NestedMap(klObj.Object, "spec", "registrationConfiguration")
	if err != nil {
		return fmt.Errorf("restore registrationConfiguration: %w", err)
	}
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
		return nil
	}
	return unstructured.SetNestedMap(klObj.Object, reg, "spec", "registrationConfiguration")
}

// rebuildRestoredManifests rebuilds the manifest list by identity rather than by
// shifting indices, so removing one staged Secret never misaligns another. It
// reports whether the target Secret this migration added was removed.
func rebuildRestoredManifests(
	work *workv1.ManifestWork, objs []*unstructured.Unstructured, klIdx int, klRaw []byte, base sourceWorkBaseline,
) ([]workv1.Manifest, bool, error) {
	rebuilt := make([]workv1.Manifest, 0, len(work.Spec.Workload.Manifests))
	removedTarget := false
	for i, obj := range objs {
		m := work.Spec.Workload.Manifests[i]
		single := []*unstructured.Unstructured{obj}
		switch {
		case i == klIdx:
			m.Raw = klRaw
		case secretManifestIndex(single, currentHubBootstrapKubeconfigName) == 0:
			// Drop the current-hub credential this migration added; restore a
			// pre-existing one verbatim.
			if base.AddedCurrentHub {
				continue
			}
			if len(base.OriginalCurrentHub) > 0 {
				m.Raw = append([]byte(nil), base.OriginalCurrentHub...)
			}
		case base.BootstrapSecretName != "" && secretManifestIndex(single, base.BootstrapSecretName) == 0:
			if !base.SecretExisted {
				removedTarget = true
				continue
			}
			raw, err := restoredTargetSecret(obj, base)
			if err != nil {
				return nil, false, err
			}
			m.Raw = raw
		}
		rebuilt = append(rebuilt, m)
	}
	return rebuilt, removedTarget, nil
}

// restoredTargetSecret returns a pre-existing target Secret with its baseline
// kubeconfig.
func restoredTargetSecret(obj *unstructured.Unstructured, base sourceWorkBaseline) ([]byte, error) {
	if base.KubeconfigAbsent {
		unstructured.RemoveNestedField(obj.Object, "data", "kubeconfig")
	} else if err := unstructured.SetNestedField(
		obj.Object, base.OriginalKubeconfig, "data", "kubeconfig",
	); err != nil {
		return nil, fmt.Errorf("restore target Secret: %w", err)
	}
	return json.Marshal(obj.Object)
}

// clearMigrationSourceMarkers removes this migration's bookkeeping from a source
// cluster after a confirmed cutover: the baseline and applied records on the work and
// the recorded mode on the ManagedCluster. Cleaning normally deletes the source
// cluster too, but a cluster that stays on the source hub must not block a later
// migration with stale markers. Markers owned by another migration are left alone.
func (s *MigrationSourceSyncer) clearMigrationSourceMarkers(ctx context.Context, cluster, migrationID string) error {
	apiClient, err := s.migrationSourceClient()
	if err != nil {
		return err
	}
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		work := &workv1.ManifestWork{}
		if err := apiClient.Get(ctx, sourceWorkKey(cluster), work); err != nil {
			if apierrors.IsNotFound(err) || runtime.IsNotRegisteredError(err) || meta.IsNoMatchError(err) {
				return nil
			}
			return err
		}
		var base sourceWorkBaseline
		owned := json.Unmarshal([]byte(work.Annotations[migrationWorkBaselineAnnotation]), &base) == nil &&
			base.MigrationID == migrationID
		if _, applied := sourceWorkAppliedGeneration(work, migrationID); !owned && !applied {
			return nil
		}
		dropMigrationMarkers(work)
		return apiClient.Update(ctx, work)
	}); err != nil {
		return fmt.Errorf("clear migration markers on work %s: %w", cluster, err)
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		mc := &clusterv1.ManagedCluster{}
		if err := apiClient.Get(ctx, types.NamespacedName{Name: cluster}, mc); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		mode := mc.Annotations[sourceMigrationMode]
		if mode != modeRecord(migrationID, true) && mode != modeRecord(migrationID, false) {
			return nil
		}
		delete(mc.Annotations, sourceMigrationMode)
		return apiClient.Update(ctx, mc)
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
