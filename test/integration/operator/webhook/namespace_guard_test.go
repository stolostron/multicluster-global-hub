// Copyright (c) 2026 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package webhook_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	globalhubv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha1"
	globalhubv1alpha4 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	"github.com/stolostron/multicluster-global-hub/pkg/utils"
)

// CVE-2026-133354: OLMv0 aggregates create rights on the global hub kinds into the default
// admin/edit roles. The namespace guard must reject those creates outside the operator
// namespace at admission, while requests in the operator namespace never reach the webhook.
var _ = Describe("global hub namespace guard", Ordered, func() {
	const tenantNamespace = "guard-tenant"

	newMGH := func(namespace string) *globalhubv1alpha4.MulticlusterGlobalHub {
		return &globalhubv1alpha4.MulticlusterGlobalHub{
			ObjectMeta: metav1.ObjectMeta{Name: "multiclusterglobalhub", Namespace: namespace},
		}
	}
	newMGHA := func(namespace string) *globalhubv1alpha1.MulticlusterGlobalHubAgent {
		return &globalhubv1alpha1.MulticlusterGlobalHubAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "multiclusterglobalhubagent", Namespace: namespace},
		}
	}
	newMCM := func(namespace string) *migrationv1alpha1.ManagedClusterMigration {
		return &migrationv1alpha1.ManagedClusterMigration{
			ObjectMeta: metav1.ObjectMeta{Name: "migration", Namespace: namespace},
			Spec: migrationv1alpha1.ManagedClusterMigrationSpec{
				From:                    "hub1",
				To:                      "hub2",
				IncludedManagedClusters: []string{"cluster1"},
			},
		}
	}

	BeforeAll(func() {
		Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNamespace}})).
			To(Succeed(), "the tenant namespace should be created")
	})

	AfterAll(func() {
		ghNamespace := utils.GetDefaultNamespace()
		for _, obj := range []client.Object{newMGH(ghNamespace), newMGHA(ghNamespace), newMCM(ghNamespace)} {
			Expect(client.IgnoreNotFound(c.Delete(ctx, obj))).To(Succeed(), "cleanup of %T should succeed", obj)
		}
		Expect(client.IgnoreNotFound(c.Delete(ctx,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNamespace}}))).
			To(Succeed(), "cleanup of the tenant namespace should succeed")
	})

	expectDenied := func(obj client.Object, opts ...client.CreateOption) {
		err := c.Create(ctx, obj, opts...)
		Expect(err).To(HaveOccurred(), "creating %T in namespace %q should be denied", obj, obj.GetNamespace())
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "the denial should be Forbidden, got: %v", err)
		Expect(err.Error()).To(ContainSubstring("can only be created in the global hub operator namespace"),
			"the denial should explain the namespace restriction")
		Expect(err.Error()).NotTo(ContainSubstring(utils.GetDefaultNamespace()+"\""),
			"the denial should not name the operator namespace")
	}

	It("denies MulticlusterGlobalHub in a tenant namespace", func() {
		expectDenied(newMGH(tenantNamespace))
	})

	It("denies MulticlusterGlobalHubAgent in a tenant namespace", func() {
		expectDenied(newMGHA(tenantNamespace))
	})

	It("denies ManagedClusterMigration in a tenant namespace", func() {
		expectDenied(newMCM(tenantNamespace))
	})

	It("denies a dry-run create in a tenant namespace", func() {
		expectDenied(newMCM(tenantNamespace), client.DryRunAll)
	})

	It("records that the tenant creates reached the webhook", func() {
		Expect(guardRequests.Seen()).To(ContainElements(
			"MulticlusterGlobalHub/"+tenantNamespace,
			"MulticlusterGlobalHubAgent/"+tenantNamespace,
			"ManagedClusterMigration/"+tenantNamespace,
		), "every tenant create should have been routed to the guard")
	})

	It("admits all three kinds in the operator namespace without calling the webhook", func() {
		ghNamespace := utils.GetDefaultNamespace()
		Expect(c.Create(ctx, newMGH(ghNamespace))).To(Succeed(),
			"MulticlusterGlobalHub in the operator namespace should be admitted")
		Expect(c.Create(ctx, newMGHA(ghNamespace))).To(Succeed(),
			"MulticlusterGlobalHubAgent in the operator namespace should be admitted")
		Expect(c.Create(ctx, newMCM(ghNamespace))).To(Succeed(),
			"ManagedClusterMigration in the operator namespace should be admitted")

		for _, kind := range []string{"MulticlusterGlobalHub", "MulticlusterGlobalHubAgent", "ManagedClusterMigration"} {
			Expect(guardRequests.Seen()).NotTo(ContainElement(kind+"/"+ghNamespace),
				"the namespaceSelector should keep %s creates in the operator namespace away from the webhook", kind)
		}
	})

	It("still allows updates and deletes in the operator namespace", func() {
		ghNamespace := utils.GetDefaultNamespace()
		mcm := &migrationv1alpha1.ManagedClusterMigration{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(newMCM(ghNamespace)), mcm)).To(Succeed())
		mcm.Labels = map[string]string{"updated": "true"}
		Expect(c.Update(ctx, mcm)).To(Succeed(), "updating a ManagedClusterMigration should be allowed")
		Expect(c.Delete(ctx, mcm)).To(Succeed(), "deleting a ManagedClusterMigration should be allowed")
	})
})
