// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package webhook

import (
	"fmt"

	admissionv1 "k8s.io/api/admission/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/stolostron/multicluster-global-hub/pkg/utils"
)

// guardedKinds are the global hub custom resources that are only honored in the operator
// namespace. OLMv0 aggregates create rights on them into the default admin and edit roles,
// so a namespace tenant can create them in any namespace it controls (CVE-2026-133354).
// The controllers already ignore such objects; the admission guard rejects them up front so
// the requester gets an explicit error instead of an object that never reconciles.
var guardedKinds = map[string]string{
	"MulticlusterGlobalHub":      "operator.open-cluster-management.io",
	"MulticlusterGlobalHubAgent": "operator.open-cluster-management.io",
	"ManagedClusterMigration":    "global-hub.open-cluster-management.io",
}

// isGuardedKind reports whether the request targets one of the guarded kinds in its own API
// group, so a same-named kind from another group does not inherit this policy.
func isGuardedKind(req admission.Request) bool {
	group, ok := guardedKinds[req.Kind.Kind]
	return ok && req.Kind.Group == group
}

// guardNamespace denies the creation of a guarded kind outside the operator namespace.
//
// The webhook entry that routes these kinds here is CREATE-only and its namespaceSelector
// excludes the operator namespace, so supported requests never reach the webhook. The checks
// are repeated here so the handler stays correct even if the entry is edited. Updates and
// deletes are always allowed: an admin must still be able to remove finalizers from, and
// delete, objects that were created before the guard existed.
func guardNamespace(req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create {
		return admission.Allowed("")
	}
	namespace := utils.GetDefaultNamespace()
	if req.Namespace == namespace {
		return admission.Allowed("")
	}
	// one line for the cluster admin; nothing is written into the requester's namespace
	log.Infow("denied creating a global hub resource outside the operator namespace",
		"kind", req.Kind.Kind, "namespace", req.Namespace, "name", req.Name,
		"user", req.UserInfo.Username)
	return admission.Denied(fmt.Sprintf("%s can only be created in the global hub operator namespace",
		req.Kind.Kind))
}
