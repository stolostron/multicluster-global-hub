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

package agent

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	globalhubv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha1"
	globalhubv1alpha4 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/config"
	"github.com/stolostron/multicluster-global-hub/pkg/utils"
)

// The operator cache is scoped to the operator namespace (CVE-2026-133354), so a
// MulticlusterGlobalHub, MulticlusterGlobalHubAgent or ManagedClusterMigration created
// in another namespace must stay invisible to the manager's client. A unique tenant
// namespace per run avoids colliding with a namespace left Terminating by an earlier
// run (envtest has no namespace controller).
var _ = Describe("cache scoping", Ordered, func() {
	tenantNamespace := fmt.Sprintf("tenant-%s", rand.String(6))

	BeforeAll(func() {
		By("By creating a tenant namespace " + tenantNamespace)
		err := runtimeClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: tenantNamespace,
			},
		})
		if err != nil {
			Expect(errors.IsAlreadyExists(err)).To(BeTrue(),
				"a failed tenant namespace create may only be an AlreadyExists, anything else must fail the suite")
		}

		DeferCleanup(func() {
			By("By cleaning up the tenant namespace")
			err := runtimeClient.Delete(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: tenantNamespace,
				},
			})
			if err != nil {
				// tolerate NotFound: envtest keeps namespaces Terminating, so an
				// earlier cleanup may have removed it already
				Expect(errors.IsNotFound(err)).To(BeTrue(),
					"a failed tenant namespace delete may only be a NotFound, anything else must fail the suite")
			}
		})
	})

	It("Should ignore a misplaced MulticlusterGlobalHub created outside the operator namespace", func() {
		By("By creating a misplaced MulticlusterGlobalHub in the tenant namespace")
		tenantMgh := &globalhubv1alpha4.MulticlusterGlobalHub{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "multiclusterglobalhub",
				Namespace: tenantNamespace,
			},
		}
		Expect(runtimeClient.Create(ctx, tenantMgh)).Should(Succeed(),
			"the misplaced MulticlusterGlobalHub must be creatable through the direct client, "+
				"so the scoped-cache assertion below observes a real tenant object")

		DeferCleanup(func() {
			By("By cleaning up the misplaced MulticlusterGlobalHub")
			err := runtimeClient.Delete(ctx, tenantMgh)
			if err != nil {
				Expect(errors.IsNotFound(err)).To(BeTrue(),
					"a failed cleanup may only be a NotFound if the object is already gone")
			}
			Eventually(func() bool {
				return errors.IsNotFound(runtimeClient.Get(ctx, types.NamespacedName{
					Namespace: tenantNamespace,
					Name:      tenantMgh.Name,
				}, &globalhubv1alpha4.MulticlusterGlobalHub{}))
			}, time.Second*10, time.Second*1).Should(BeTrue(),
				"the misplaced MulticlusterGlobalHub must be gone before the suite ends, "+
					"so later runs are unaffected")
		})

		By("By checking the operator cache only reports the MulticlusterGlobalHub of the operator namespace")
		Consistently(func() bool {
			// mgr.GetClient() reads through the namespace-scoped cache, while the
			// misplaced instance exists in the tenant namespace
			existingMGH, err := config.GetMulticlusterGlobalHub(ctx, mgr.GetClient())
			if err != nil {
				return false
			}
			if existingMGH == nil {
				return false
			}
			// the returned instance is always the one of the operator namespace
			// (the suite instance named MGHName), never the tenant one
			return existingMGH.Namespace == utils.GetDefaultNamespace() && existingMGH.Name == MGHName
		}, time.Second*5, time.Second*1).Should(BeTrue(),
			"GetMulticlusterGlobalHub must keep returning the MulticlusterGlobalHub of the operator namespace "+
				"("+utils.GetDefaultNamespace()+"/"+MGHName+") and never the tenant one, "+
				"while the tenant instance exists")
	})

	It("Should ignore a misplaced MulticlusterGlobalHubAgent created outside the operator namespace", func() {
		By("By creating a misplaced MulticlusterGlobalHubAgent in the tenant namespace")
		tenantMgha := &globalhubv1alpha1.MulticlusterGlobalHubAgent{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "multiclusterglobalhubagent",
				Namespace: tenantNamespace,
			},
		}
		Expect(runtimeClient.Create(ctx, tenantMgha)).Should(Succeed(),
			"the misplaced MulticlusterGlobalHubAgent must be creatable through the direct client, "+
				"so the scoped-cache assertion below observes a real tenant object")

		DeferCleanup(func() {
			By("By cleaning up the misplaced MulticlusterGlobalHubAgent")
			err := runtimeClient.Delete(ctx, tenantMgha)
			if err != nil {
				Expect(errors.IsNotFound(err)).To(BeTrue(),
					"a failed cleanup may only be a NotFound if the object is already gone")
			}
			Eventually(func() bool {
				return errors.IsNotFound(runtimeClient.Get(ctx, types.NamespacedName{
					Namespace: tenantNamespace,
					Name:      tenantMgha.Name,
				}, &globalhubv1alpha1.MulticlusterGlobalHubAgent{}))
			}, time.Second*10, time.Second*1).Should(BeTrue(),
				"the misplaced MulticlusterGlobalHubAgent must be gone before the suite ends, "+
					"so later runs are unaffected")
		})

		By("By checking the operator cache never reports the tenant MulticlusterGlobalHubAgent")
		Consistently(func() bool {
			// mgr.GetClient() reads through the namespace-scoped cache, while the
			// misplaced instance exists in the tenant namespace. There is no agent
			// instance in the operator namespace in this suite, so the helper must
			// return nil rather than the tenant one.
			existingMGHA, err := config.GetMulticlusterGlobalHubAgent(ctx, mgr.GetClient())
			if err != nil {
				return false
			}
			return existingMGHA == nil || existingMGHA.Namespace == utils.GetDefaultNamespace()
		}, time.Second*5, time.Second*1).Should(BeTrue(),
			"GetMulticlusterGlobalHubAgent must never report the tenant MulticlusterGlobalHubAgent: "+
				"the scoped cache can only see the operator namespace "+utils.GetDefaultNamespace())
	})

	It("Should ignore a misplaced ManagedClusterMigration created outside the operator namespace", func() {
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
		Expect(runtimeClient.Create(ctx, tenantMcm)).Should(Succeed(),
			"the misplaced ManagedClusterMigration must be creatable through the direct client, "+
				"so the scoped-cache assertion below observes a real tenant object")

		DeferCleanup(func() {
			By("By cleaning up the misplaced ManagedClusterMigration")
			err := runtimeClient.Delete(ctx, tenantMcm)
			if err != nil {
				Expect(errors.IsNotFound(err)).To(BeTrue(),
					"a failed cleanup may only be a NotFound if the object is already gone")
			}
			Eventually(func() bool {
				return errors.IsNotFound(runtimeClient.Get(ctx, types.NamespacedName{
					Namespace: tenantNamespace,
					Name:      tenantMcm.Name,
				}, &migrationv1alpha1.ManagedClusterMigration{}))
			}, time.Second*10, time.Second*1).Should(BeTrue(),
				"the misplaced ManagedClusterMigration must be gone before the suite ends, "+
					"so later runs are unaffected")
		})

		By("By checking a cluster-wide list through the operator cache never contains the tenant one")
		Consistently(func() bool {
			mcmList := &migrationv1alpha1.ManagedClusterMigrationList{}
			if err := mgr.GetClient().List(ctx, mcmList); err != nil {
				return false
			}
			for i := range mcmList.Items {
				if mcmList.Items[i].Namespace == tenantNamespace {
					return false
				}
			}
			return true
		}, time.Second*5, time.Second*1).Should(BeTrue(),
			"a cluster-wide List of ManagedClusterMigration through the scoped cache must never contain "+
				"the tenant instance in "+tenantNamespace)
	})

	It("Should fail a list that explicitly requests a namespace unknown to the cache", func() {
		By("By creating a misplaced MulticlusterGlobalHub in the tenant namespace")
		tenantMgh := &globalhubv1alpha4.MulticlusterGlobalHub{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tenant-mgh",
				Namespace: tenantNamespace,
			},
		}
		Expect(runtimeClient.Create(ctx, tenantMgh)).Should(Succeed(),
			"the misplaced MulticlusterGlobalHub must be creatable through the direct client, "+
				"so the list below could leak it if the cache were not scoped")

		DeferCleanup(func() {
			By("By cleaning up the misplaced MulticlusterGlobalHub")
			err := runtimeClient.Delete(ctx, tenantMgh)
			if err != nil {
				Expect(errors.IsNotFound(err)).To(BeTrue(),
					"a failed cleanup may only be a NotFound if the object is already gone")
			}
		})

		By("By listing the tenant namespace explicitly through the cached client")
		// Real semantics, recorded by this test: the MulticlusterGlobalHub informer only
		// caches the operator namespace, so an explicit client.InNamespace request for a
		// non-configured namespace is rejected by the cache with an error naming the
		// namespace, instead of silently returning an empty or partial list.
		mghList := &globalhubv1alpha4.MulticlusterGlobalHubList{}
		err := mgr.GetClient().List(ctx, mghList, client.InNamespace(tenantNamespace))
		Expect(err).To(HaveOccurred(),
			"listing a namespace unknown to the scoped cache must fail loudly instead of "+
				"returning an empty or partial list that hides the tenant object")
		Expect(err.Error()).To(ContainSubstring("unknown namespace for the cache"),
			"the cache error must name the cache scoping as the cause")
		Expect(err.Error()).To(ContainSubstring(tenantNamespace),
			"the cache error must name the requested tenant namespace")
	})
})
