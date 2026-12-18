/*
Copyright 2026 Red Hat, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package config

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	globalhubv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha1"
	globalhubv1alpha4 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
)

func TestByObjectConfig(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "multicluster-global-hub")

	byObject := byObjectConfig()
	expectedNamespace := "multicluster-global-hub"

	found := map[string]bool{}
	for obj, cfg := range byObject {
		var kind string
		switch obj.(type) {
		case *corev1.Secret:
			kind = "Secret"
		case *corev1.PersistentVolumeClaim:
			kind = "PersistentVolumeClaim"
		case *appsv1.Deployment:
			kind = "Deployment"
		case *globalhubv1alpha4.MulticlusterGlobalHub:
			kind = "MulticlusterGlobalHub"
		case *globalhubv1alpha1.MulticlusterGlobalHubAgent:
			kind = "MulticlusterGlobalHubAgent"
		case *migrationv1alpha1.ManagedClusterMigration:
			kind = "ManagedClusterMigration"
		default:
			continue
		}
		found[kind] = true

		nsConfig, ok := cfg.Namespaces[expectedNamespace]
		if !ok {
			t.Errorf("expected %s to be scoped to namespace %q, got %v", kind, expectedNamespace, cfg.Namespaces)
		}
		// the three guarded kinds are scoped like the Secrets: with an empty cache config
		if ok && (kind == "MulticlusterGlobalHub" || kind == "MulticlusterGlobalHubAgent" ||
			kind == "ManagedClusterMigration" || kind == "Secret") &&
			(nsConfig.LabelSelector != nil || nsConfig.FieldSelector != nil) {
			t.Errorf("expected %s to be scoped with an empty cache config, got %v", kind, nsConfig)
		}
	}

	// the three guarded kinds must be present
	for _, kind := range []string{
		"MulticlusterGlobalHub", "MulticlusterGlobalHubAgent", "ManagedClusterMigration",
	} {
		if !found[kind] {
			t.Errorf("expected %s to be present in ByObject", kind)
		}
	}

	// existing entries keep their kind and their namespace scoping
	for _, kind := range []string{"Secret", "PersistentVolumeClaim", "Deployment"} {
		if !found[kind] {
			t.Errorf("expected existing kind %s to still be present in ByObject", kind)
		}
	}
}
