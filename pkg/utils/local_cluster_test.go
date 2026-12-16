// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"

	"github.com/stolostron/multicluster-global-hub/pkg/constants"
)

func TestIsLocalManagedCluster(t *testing.T) {
	assert.False(t, IsLocalManagedCluster(nil))
	assert.True(t, IsLocalManagedCluster(&clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalClusterName},
	}))
	assert.True(t, IsLocalManagedCluster(&clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "acm-local-cluster",
			Labels: map[string]string{constants.LocalClusterName: "true"},
		},
	}))
	assert.False(t, IsLocalManagedCluster(&clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "spoke-cluster",
			Labels: map[string]string{constants.LocalClusterName: "false"},
		},
	}))
}
