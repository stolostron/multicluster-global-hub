// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package migration

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	workv1 "open-cluster-management.io/api/work/v1"
)

// Internal Global Hub-only wire contract paired with stolostron/managedcluster-import-controller#1465
// (replacing stolostron/managedcluster-import-controller#1339).
// No credentials appear in annotations; the digest binds the workload containing them.
//
// The import controller defines the same strings in
// pkg/controller/manifestwork/migration_window.go (opt-in, request, 30m maximum) and
// pkg/controller/manifestwork/migration_window_lifecycle.go (active, closed). The two
// repositories must change these values together; TestMigrationWindowWireContractIsPinned
// fails on any one-sided edit so the paired change is not forgotten.
const (
	migrationWindowOptIn   = "global-hub.open-cluster-management.io/allow-manifestwork-update"
	migrationWindowRequest = "global-hub.open-cluster-management.io/migration-work-request"
	migrationWindowActive  = "global-hub.open-cluster-management.io/migration-work-active"
	migrationWindowClosed  = "global-hub.open-cluster-management.io/migration-work-closed"

	maxMigrationWindowDuration = 30 * time.Minute

	// windowRenewMargin renews a request this long before it expires, so a stage that
	// outlives one window never lets the import controller restore ReadOnly mid-stage.
	windowRenewMargin = 2 * time.Minute
)

type migrationWorkRequest struct {
	Version         string `json:"version"`
	MigrationID     string `json:"migrationID"`
	WorkUID         string `json:"workUID"`
	PayloadSHA256   string `json:"payloadSHA256"`
	BootstrapSecret string `json:"bootstrapSecret"`
	ExpiresAt       string `json:"expiresAt"`
}

// workloadDigest is the SHA-256 of json.Marshal(work.Spec.Workload), matching the
// serialization the import controller uses to bind a request to its payload.
func workloadDigest(work *workv1.ManifestWork) (string, error) {
	payload, err := json.Marshal(work.Spec.Workload)
	if err != nil {
		return "", fmt.Errorf("encode migration workload: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(payload)), nil
}

// parseMigrationWorkRequest decodes a request or acknowledgement annotation value.
func parseMigrationWorkRequest(raw string) (migrationWorkRequest, bool) {
	var req migrationWorkRequest
	if raw == "" || json.Unmarshal([]byte(raw), &req) != nil {
		return migrationWorkRequest{}, false
	}
	return req, true
}

// ownedByMigration reports whether a request annotation value was written for migrationID.
func ownedByMigration(raw, migrationID string) bool {
	req, ok := parseMigrationWorkRequest(raw)
	return ok && migrationID != "" && req.MigrationID == migrationID
}

// requestExpiresAt returns the expiry encoded in a request annotation value.
func requestExpiresAt(raw string) (time.Time, bool) {
	req, ok := parseMigrationWorkRequest(raw)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, req.ExpiresAt)
	return t, err == nil
}

func newMigrationWindowRequest(
	work *workv1.ManifestWork,
	migrationID, bootstrapSecret string,
	deadline, now time.Time,
) (string, error) {
	if work == nil || work.UID == "" || work.Namespace == "" || work.Name != work.Namespace+"-klusterlet" ||
		!work.DeletionTimestamp.IsZero() {
		return "", fmt.Errorf("migration window requires an existing, non-deleting source klusterlet work")
	}
	if migrationID == "" || bootstrapSecret == "" {
		return "", fmt.Errorf("migration window requires migration and bootstrap secret identities")
	}
	// Match the serialized deadline's precision when checking whether it is usable,
	// and clamp to the import controller's 30m maximum window duration.
	maxDeadline := now.Add(maxMigrationWindowDuration)
	if deadline.After(maxDeadline) {
		deadline = maxDeadline
	}
	deadline = deadline.UTC().Truncate(time.Second)
	if !deadline.After(now) {
		return "", fmt.Errorf("migration window deadline has expired")
	}
	digest, err := workloadDigest(work)
	if err != nil {
		return "", err
	}
	request := migrationWorkRequest{
		Version: "v1", MigrationID: migrationID, WorkUID: string(work.UID), BootstrapSecret: bootstrapSecret,
		PayloadSHA256: digest, ExpiresAt: deadline.Format(time.RFC3339),
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return "", fmt.Errorf("encode migration request: %w", err)
	}
	return string(encoded), nil
}
