// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package utils

import (
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stolostron/multicluster-global-hub/pkg/constants"
)

// IsLocalManagedCluster reports whether obj is the hub's local ManagedCluster.
func IsLocalManagedCluster(obj client.Object) bool {
	if obj == nil {
		return false
	}
	labels := obj.GetLabels()
	if labels != nil && labels[constants.LocalClusterName] == "true" {
		return true
	}
	return obj.GetName() == constants.LocalClusterName
}
