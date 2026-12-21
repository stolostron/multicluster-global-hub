// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package migration

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	workv1 "open-cluster-management.io/api/work/v1"
)

func TestMigrationWindowRequestBindsWorkAndPayload(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	work := &workv1.ManifestWork{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke-klusterlet", Namespace: "spoke", UID: "work-1"},
	}
	work.Spec.Workload.Manifests = []workv1.Manifest{
		{
			RawExtension: runtime.RawExtension{
				Raw: []byte(
					`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target",` +
						`"namespace":"open-cluster-management-agent"}}`,
				),
			},
		},
	}
	encoded, err := newMigrationWindowRequest(work, "migration-1", "bootstrap-target", now.Add(time.Minute), now)
	if err != nil {
		t.Fatal(err)
	}
	var request map[string]string
	if err := json.Unmarshal([]byte(encoded), &request); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(work.Spec.Workload)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{
		"version": "v1", "migrationID": "migration-1", "workUID": "work-1", "bootstrapSecret": "bootstrap-target",
		"payloadSHA256": fmt.Sprintf("%x", sha256.Sum256(payload)), "expiresAt": "2026-12-09T00:01:00Z",
	}
	if len(request) != len(expected) {
		t.Fatalf("unexpected wire fields: %v", request)
	}
	for key, value := range expected {
		if request[key] != value {
			t.Errorf("%s = %q, want %q", key, request[key], value)
		}
	}
	recreated := work.DeepCopy()
	recreated.UID = ""
	if _, err := newMigrationWindowRequest(
		recreated, "migration-1", "bootstrap-target", now.Add(time.Minute), now,
	); err == nil {
		t.Error("accepted a work without server identity")
	}
	if _, err := newMigrationWindowRequest(work, "migration-1", "bootstrap-target", now, now); err == nil {
		t.Error("accepted an expired deadline")
	}
	if _, err := newMigrationWindowRequest(work, "", "bootstrap-target", now.Add(time.Minute), now); err == nil {
		t.Error("accepted missing migration identity")
	}
}

// TestMigrationWindowWireContractIsPinned fails on a one-sided rename. The import
// controller (stolostron/managedcluster-import-controller, package
// pkg/controller/manifestwork) matches these exact strings; change both repositories
// together before updating this test.
func TestMigrationWindowWireContractIsPinned(t *testing.T) {
	pinned := map[string]string{
		migrationWindowOptIn:   "global-hub.open-cluster-management.io/allow-manifestwork-update",
		migrationWindowRequest: "global-hub.open-cluster-management.io/migration-work-request",
		migrationWindowActive:  "global-hub.open-cluster-management.io/migration-work-active",
		migrationWindowClosed:  "global-hub.open-cluster-management.io/migration-work-closed",
	}
	for got, want := range pinned {
		if got != want {
			t.Errorf("wire annotation %q drifted from the import controller contract %q", got, want)
		}
	}
	if maxMigrationWindowDuration != 30*time.Minute {
		t.Errorf(
			"maxMigrationWindowDuration = %s, the import controller rejects requests beyond 30m",
			maxMigrationWindowDuration,
		)
	}
	var fields map[string]interface{}
	raw, err := json.Marshal(migrationWorkRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"version", "migrationID", "workUID", "payloadSHA256", "bootstrapSecret", "expiresAt"} {
		if _, ok := fields[key]; !ok {
			t.Errorf("request JSON is missing wire field %q", key)
		}
	}
	if len(fields) != 6 {
		t.Errorf("request JSON has unexpected wire fields: %v", fields)
	}
}

func TestRequestExpiresAtReadsWireDeadline(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	work := &workv1.ManifestWork{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke-klusterlet", Namespace: "spoke", UID: "work-1"},
	}
	encoded, err := newMigrationWindowRequest(work, "migration-1", "bootstrap-target", now.Add(time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := requestExpiresAt(encoded)
	if !ok || !got.Equal(now.Add(maxMigrationWindowDuration)) {
		t.Fatalf("requestExpiresAt = %s, %v; want the 30m clamp", got, ok)
	}
	if _, ok := requestExpiresAt("not-json"); ok {
		t.Error("accepted a malformed request")
	}
}
