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

package webhook_test

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	globalhubv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha1"
	globalhubv1alpha4 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	"github.com/stolostron/multicluster-global-hub/pkg/utils"
)

// The guard webhook entry denies creates of MulticlusterGlobalHub, MulticlusterGlobalHubAgent
// and ManagedClusterMigration outside the operator namespace (and non-canonical names for
// MGH/MGHA) at the API server level. These specs go through a real envtest API server and a
// real MutatingWebhookConfiguration, not through the handler directly. The tenant namespace
// is unique per run, because envtest has no namespace controller and a fixed name could
// collide with a namespace left Terminating by an earlier run.
var _ = Describe("Admission guard", Ordered, func() {
	tenantNamespace := fmt.Sprintf("guard-tenant-%s", rand.String(6))

	BeforeAll(func() {
		By("By creating a tenant namespace " + tenantNamespace)
		err := c.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: tenantNamespace,
			},
		})
		if err != nil {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(),
				"a failed tenant namespace create may only be an AlreadyExists, anything else must fail the suite")
		}

		DeferCleanup(func() {
			By("By deleting the tenant namespace")
			err := c.Delete(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: tenantNamespace,
				},
			})
			if err != nil {
				// tolerate NotFound: envtest keeps namespaces Terminating
				Expect(apierrors.IsNotFound(err)).To(BeTrue(),
					"a failed tenant namespace delete may only be a NotFound, anything else must fail the suite")
			}
		})
	})

	It("should deny a MulticlusterGlobalHub created in a tenant namespace", func() {
		By("By creating a misplaced MulticlusterGlobalHub in the tenant namespace")
		tenantMgh := &globalhubv1alpha4.MulticlusterGlobalHub{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "multiclusterglobalhub",
				Namespace: tenantNamespace,
			},
		}
		err := c.Create(ctx, tenantMgh, &client.CreateOptions{})
		Expect(err).To(HaveOccurred(),
			"the guard must reject the create of a MulticlusterGlobalHub in a tenant namespace")
		Expect(apierrors.IsForbidden(err)).To(BeTrue(),
			"the denial must come from the admission guard, not from schema validation or RBAC")
		Expect(err.Error()).To(ContainSubstring(`must be created in namespace "`+utils.GetDefaultNamespace()+`"`),
			"the denial message must name the operator namespace, so the guard message is distinguishable "+
				"from any other API rejection")
	})

	It("should deny a MulticlusterGlobalHubAgent created in a tenant namespace", func() {
		By("By creating a misplaced MulticlusterGlobalHubAgent in the tenant namespace")
		tenantMgha := &globalhubv1alpha1.MulticlusterGlobalHubAgent{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "multiclusterglobalhubagent",
				Namespace: tenantNamespace,
			},
		}
		err := c.Create(ctx, tenantMgha, &client.CreateOptions{})
		Expect(err).To(HaveOccurred(),
			"the guard must reject the create of a MulticlusterGlobalHubAgent in a tenant namespace")
		Expect(apierrors.IsForbidden(err)).To(BeTrue(),
			"the denial must come from the admission guard, not from schema validation or RBAC")
		Expect(err.Error()).To(ContainSubstring(`must be created in namespace "`+utils.GetDefaultNamespace()+`"`),
			"the denial message must name the operator namespace, so the guard message is distinguishable "+
				"from any other API rejection")
	})

	It("should deny a ManagedClusterMigration created in a tenant namespace", func() {
		By("By creating a misplaced ManagedClusterMigration in the tenant namespace")
		tenantMcm := &migrationv1alpha1.ManagedClusterMigration{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tenant-migration",
				Namespace: tenantNamespace,
			},
			Spec: migrationv1alpha1.ManagedClusterMigrationSpec{
				IncludedManagedClusters: []string{"cluster1"},
				From:                    "source-hub",
				To:                      "target-hub",
			},
		}
		err := c.Create(ctx, tenantMcm, &client.CreateOptions{})
		Expect(err).To(HaveOccurred(),
			"the guard must reject the create of a ManagedClusterMigration in a tenant namespace")
		Expect(apierrors.IsForbidden(err)).To(BeTrue(),
			"the denial must come from the admission guard, not from schema validation or RBAC")
		Expect(err.Error()).To(ContainSubstring(`may only be created in namespace "`+utils.GetDefaultNamespace()+`"`),
			"the denial message must name the operator namespace, so the guard message is distinguishable "+
				"from any other API rejection")
	})

	It("should admit a ManagedClusterMigration with an arbitrary name in the operator namespace", func() {
		By("By creating a ManagedClusterMigration in the operator namespace")
		mcm := &migrationv1alpha1.ManagedClusterMigration{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "migration-sample",
				Namespace: utils.GetDefaultNamespace(),
			},
			Spec: migrationv1alpha1.ManagedClusterMigrationSpec{
				IncludedManagedClusters: []string{"cluster1"},
				From:                    "source-hub",
				To:                      "target-hub",
			},
		}
		Expect(c.Create(ctx, mcm, &client.CreateOptions{})).To(Succeed(),
			"a valid ManagedClusterMigration in the operator namespace must be admitted: "+
				"the guard only restricts the namespace, not the name")

		DeferCleanup(func() {
			By("By deleting the admitted ManagedClusterMigration")
			Expect(c.Delete(ctx, mcm, &client.DeleteOptions{})).To(Succeed(),
				"the admitted ManagedClusterMigration must be deletable, so later specs start from a clean state")
		})
	})

	It("should admit the canonical MulticlusterGlobalHub in the operator namespace", func() {
		By("By creating the canonical MulticlusterGlobalHub in the operator namespace")
		mgh := &globalhubv1alpha4.MulticlusterGlobalHub{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "multiclusterglobalhub",
				Namespace: utils.GetDefaultNamespace(),
			},
		}
		Expect(c.Create(ctx, mgh, &client.CreateOptions{})).To(Succeed(),
			"the canonical MulticlusterGlobalHub in the operator namespace must be admitted: "+
				"a supported install must keep working")

		DeferCleanup(func() {
			By("By deleting the admitted MulticlusterGlobalHub")
			Expect(c.Delete(ctx, mgh, &client.DeleteOptions{})).To(Succeed(),
				"the admitted MulticlusterGlobalHub must be deletable, so later specs start from a clean state")
		})
	})

	It("should deny a MulticlusterGlobalHub with a non-canonical name in the operator namespace", func() {
		By("By creating a MulticlusterGlobalHub with a non-canonical name in the operator namespace")
		rogueMgh := &globalhubv1alpha4.MulticlusterGlobalHub{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "rogue-hub",
				Namespace: utils.GetDefaultNamespace(),
			},
		}
		err := c.Create(ctx, rogueMgh, &client.CreateOptions{})
		Expect(err).To(HaveOccurred(),
			"the guard must reject a MulticlusterGlobalHub with a non-canonical name, even in the "+
				"operator namespace")
		Expect(apierrors.IsForbidden(err)).To(BeTrue(),
			"the denial must come from the admission guard, not from schema validation or RBAC")
		Expect(err.Error()).To(ContainSubstring(`only one MulticlusterGlobalHub named "multiclusterglobalhub"`),
			"the denial message must name the canonical name, so the guard message is distinguishable "+
				"from any other API rejection")
	})

	It("should deny a MulticlusterGlobalHub created with a generateName in the operator namespace", func() {
		By("By creating a MulticlusterGlobalHub with an empty name (generateName)")
		generatedMgh := &globalhubv1alpha4.MulticlusterGlobalHub{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "rogue-",
				Namespace:    utils.GetDefaultNamespace(),
			},
		}
		err := c.Create(ctx, generatedMgh, &client.CreateOptions{})
		Expect(err).To(HaveOccurred(),
			"the guard must reject a generateName create: an empty name can never equal the canonical name")
		Expect(apierrors.IsForbidden(err)).To(BeTrue(),
			"the denial must come from the admission guard, not from schema validation or RBAC")
		Expect(err.Error()).To(ContainSubstring(`only one MulticlusterGlobalHub named "multiclusterglobalhub"`),
			"the denial message must name the canonical name, so the guard message is distinguishable "+
				"from any other API rejection")
	})

	It("should admit the canonical MulticlusterGlobalHubAgent in the operator namespace", func() {
		By("By creating the canonical MulticlusterGlobalHubAgent in the operator namespace")
		mgha := &globalhubv1alpha1.MulticlusterGlobalHubAgent{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "multiclusterglobalhubagent",
				Namespace: utils.GetDefaultNamespace(),
			},
		}
		Expect(c.Create(ctx, mgha, &client.CreateOptions{})).To(Succeed(),
			"the canonical MulticlusterGlobalHubAgent in the operator namespace must be admitted: "+
				"a supported install must keep working")

		DeferCleanup(func() {
			By("By deleting the admitted MulticlusterGlobalHubAgent")
			err := c.Delete(ctx, mgha, &client.DeleteOptions{})
			if err != nil {
				Expect(apierrors.IsNotFound(err)).To(BeTrue(),
					"a failed cleanup may only be a NotFound if the object is already gone")
			}
		})
	})

	It("should deny a server-side apply of a MulticlusterGlobalHub in a tenant namespace", func() {
		By("By applying a MulticlusterGlobalHub to the tenant namespace")
		tenantMgh := &globalhubv1alpha4.MulticlusterGlobalHub{
			TypeMeta: metav1.TypeMeta{
				APIVersion: "operator.open-cluster-management.io/v1alpha4",
				Kind:       "MulticlusterGlobalHub",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      "multiclusterglobalhub",
				Namespace: tenantNamespace,
			},
		}
		// a server-side apply of a non-existent object is a CREATE admission, so the
		// guard must deny it like any other create
		err := c.Patch(ctx, tenantMgh, client.Apply, client.FieldOwner("guard-test"), client.ForceOwnership)
		Expect(err).To(HaveOccurred(),
			"the guard must reject a server-side apply into a tenant namespace, because it is a CREATE admission")
		Expect(apierrors.IsForbidden(err)).To(BeTrue(),
			"the denial must come from the admission guard, not from schema validation or RBAC")
		Expect(err.Error()).To(ContainSubstring(`must be created in namespace "`+utils.GetDefaultNamespace()+`"`),
			"the denial message must name the operator namespace, so the guard message is distinguishable "+
				"from any other API rejection")
	})

	It("should deny a dry-run create of a MulticlusterGlobalHub in a tenant namespace", func() {
		By("By dry-run creating a MulticlusterGlobalHub in the tenant namespace")
		tenantMgh := &globalhubv1alpha4.MulticlusterGlobalHub{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "multiclusterglobalhub",
				Namespace: tenantNamespace,
			},
		}
		// dry-run creates still run through the admission chain, so the guard must
		// deny them without persisting anything
		err := c.Create(ctx, tenantMgh, &client.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		Expect(err).To(HaveOccurred(),
			"the guard must reject a dry-run create in a tenant namespace: dry-run still passes through admission")
		Expect(apierrors.IsForbidden(err)).To(BeTrue(),
			"the denial must come from the admission guard, not from schema validation or RBAC")
		Expect(err.Error()).To(ContainSubstring(`must be created in namespace "`+utils.GetDefaultNamespace()+`"`),
			"the denial message must name the operator namespace, so the guard message is distinguishable "+
				"from any other API rejection")

		By("By checking the dry-run create persisted nothing")
		err = c.Get(ctx, client.ObjectKeyFromObject(tenantMgh), &globalhubv1alpha4.MulticlusterGlobalHub{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(),
			"a denied dry-run create must not have persisted the tenant MulticlusterGlobalHub")
	})
})
