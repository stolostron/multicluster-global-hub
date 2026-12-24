package controllers

import (
	"fmt"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/config"
	"github.com/stolostron/multicluster-global-hub/operator/pkg/controllers/networkpolicy"
	testutils "github.com/stolostron/multicluster-global-hub/test/integration/utils"
)

// go test ./test/integration/operator/controllers -ginkgo.focus "networkpolicy" -v
var _ = Describe("networkpolicy", Ordered, func() {
	var mgh *v1alpha4.MulticlusterGlobalHub
	var namespace string
	var reconciler *networkpolicy.NetworkPolicyReconciler

	BeforeAll(func() {
		namespace = fmt.Sprintf("namespace-%s", rand.String(6))
		// operand CR lookups are scoped to the operator namespace
		Expect(os.Setenv("POD_NAMESPACE", namespace)).To(Succeed(), "failed to set POD_NAMESPACE to the test operator namespace")
		mghName := "test-mgh"

		// Create namespace
		err := runtimeClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		})
		Expect(err).To(Succeed())

		// Create MGH
		mgh = &v1alpha4.MulticlusterGlobalHub{
			ObjectMeta: metav1.ObjectMeta{
				Name:      mghName,
				Namespace: namespace,
			},
			Spec: v1alpha4.MulticlusterGlobalHubSpec{},
		}
		Expect(runtimeClient.Create(ctx, mgh)).To(Succeed())
		Expect(runtimeClient.Get(ctx, client.ObjectKeyFromObject(mgh), mgh)).To(Succeed())
	})

	It("should start the networkpolicy controller", func() {
		initOption := config.ControllerOption{
			Manager:    runtimeManager,
			KubeClient: kubeClient,
		}

		controller, err := networkpolicy.StartController(initOption)
		Expect(err).To(Succeed())
		Expect(controller).NotTo(BeNil())

		// Cast to get the reconciler for manual reconciliation
		var ok bool
		reconciler, ok = controller.(*networkpolicy.NetworkPolicyReconciler)
		Expect(ok).To(BeTrue())
	})

	It("should render and deploy networkpolicy manifests", func() {
		// Trigger reconciliation
		_, err := reconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: mgh.Namespace,
				Name:      mgh.Name,
			},
		})
		Expect(err).To(Succeed())

		// Verify default-deny-all NetworkPolicy is created
		Eventually(func() error {
			np := &networkingv1.NetworkPolicy{}
			return runtimeClient.Get(ctx, types.NamespacedName{
				Name:      "default-deny-all",
				Namespace: mgh.Namespace,
			}, np)
		}, 10*time.Second, 100*time.Millisecond).ShouldNot(HaveOccurred())

		// Verify allow-dns-and-api NetworkPolicy is created
		Eventually(func() error {
			np := &networkingv1.NetworkPolicy{}
			return runtimeClient.Get(ctx, types.NamespacedName{
				Name:      "allow-dns-and-api",
				Namespace: mgh.Namespace,
			}, np)
		}, 10*time.Second, 100*time.Millisecond).ShouldNot(HaveOccurred())

		// Verify multicluster-global-hub-operator NetworkPolicy is created
		Eventually(func() error {
			np := &networkingv1.NetworkPolicy{}
			return runtimeClient.Get(ctx, types.NamespacedName{
				Name:      "multicluster-global-hub-operator",
				Namespace: mgh.Namespace,
			}, np)
		}, 10*time.Second, 100*time.Millisecond).ShouldNot(HaveOccurred())

		// VolSync is not installed in envtest, so the mover policy stays absent.
		np := &networkingv1.NetworkPolicy{}
		err = runtimeClient.Get(ctx, types.NamespacedName{
			Name:      "volsync-mover",
			Namespace: mgh.Namespace,
		}, np)
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("should manage the crunchy postgres networkpolicy by annotation", func() {
		key := types.NamespacedName{Name: "multicluster-global-hub-crunchy-postgres", Namespace: mgh.Namespace}
		// The running manager may reconcile concurrently, so a reconcile error
		// (e.g. a conflict) is retried by Eventually rather than failing the spec.
		reconcileNP := func(g Gomega) {
			_, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Namespace: mgh.Namespace, Name: mgh.Name},
			})
			g.Expect(err).To(Succeed())
		}
		setAnnotation := func(value string) {
			Expect(runtimeClient.Get(ctx, client.ObjectKeyFromObject(mgh), mgh)).To(Succeed())
			if value == "" {
				delete(mgh.Annotations, "mgh-install-crunchy-operator")
			} else {
				if mgh.Annotations == nil {
					mgh.Annotations = map[string]string{}
				}
				mgh.Annotations["mgh-install-crunchy-operator"] = value
			}
			Expect(runtimeClient.Update(ctx, mgh)).To(Succeed())
		}

		// Absent without the annotation.
		Expect(errors.IsNotFound(runtimeClient.Get(ctx, key, &networkingv1.NetworkPolicy{}))).To(BeTrue())

		setAnnotation("true")
		np := &networkingv1.NetworkPolicy{}
		Eventually(func(g Gomega) {
			reconcileNP(g)
			g.Expect(runtimeClient.Get(ctx, key, np)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(np.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue("postgres-operator.crunchydata.com/cluster", "postgres"))

		setAnnotation("")
		// The reconciler reads through the manager cache, which may lag the update.
		Eventually(func(g Gomega) {
			reconcileNP(g)
			g.Expect(errors.IsNotFound(runtimeClient.Get(ctx, key, &networkingv1.NetworkPolicy{}))).To(BeTrue())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("should verify networkpolicy content", func() {
		// Check default-deny-all policy content
		np := &networkingv1.NetworkPolicy{}
		err := runtimeClient.Get(ctx, types.NamespacedName{
			Name:      "default-deny-all",
			Namespace: mgh.Namespace,
		}, np)
		Expect(err).To(Succeed())
		Expect(np.Spec.PodSelector).NotTo(BeNil())
		Expect(np.Spec.PolicyTypes).To(ContainElements(
			networkingv1.PolicyTypeIngress,
			networkingv1.PolicyTypeEgress,
		))

		// Check operator NetworkPolicy has correct labels
		operatorNP := &networkingv1.NetworkPolicy{}
		err = runtimeClient.Get(ctx, types.NamespacedName{
			Name:      "multicluster-global-hub-operator",
			Namespace: mgh.Namespace,
		}, operatorNP)
		Expect(err).To(Succeed())
		Expect(operatorNP.Labels).To(HaveKey("global-hub.open-cluster-management.io/managed-by"))
		Expect(operatorNP.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue("name", "multicluster-global-hub-operator"))
		Expect(operatorNP.Spec.PolicyTypes).To(ContainElement(networkingv1.PolicyTypeEgress))
	})

	It("should recreate networkpolicy when deleted", func() {
		// Delete one of the NetworkPolicies
		np := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "default-deny-all",
				Namespace: mgh.Namespace,
			},
		}
		err := runtimeClient.Delete(ctx, np)
		Expect(err).To(Succeed())

		// Verify it's deleted
		Eventually(func() bool {
			err := runtimeClient.Get(ctx, types.NamespacedName{
				Name:      "default-deny-all",
				Namespace: mgh.Namespace,
			}, np)
			return errors.IsNotFound(err)
		}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())

		// Trigger reconciliation
		_, err = reconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: mgh.Namespace,
				Name:      mgh.Name,
			},
		})
		Expect(err).To(Succeed())

		// Verify NetworkPolicy is recreated
		Eventually(func() error {
			return runtimeClient.Get(ctx, types.NamespacedName{
				Name:      "default-deny-all",
				Namespace: mgh.Namespace,
			}, np)
		}, 10*time.Second, 100*time.Millisecond).ShouldNot(HaveOccurred())
	})

	It("should not reconcile when MGH is paused", func() {
		// Update MGH to be paused
		mgh.Annotations = map[string]string{
			"mgh-pause": "true",
		}
		err := runtimeClient.Update(ctx, mgh)
		Expect(err).To(Succeed())

		// runtimeClient writes straight to the API server while the reconciler reads
		// through the manager's cache, so wait for the cache to observe the pause.
		Eventually(func() bool {
			cached := &v1alpha4.MulticlusterGlobalHub{}
			if err := runtimeManager.GetClient().Get(ctx, client.ObjectKeyFromObject(mgh), cached); err != nil {
				return false
			}
			return config.IsPaused(cached)
		}, 10*time.Second, 100*time.Millisecond).Should(BeTrue(), "timed out waiting for the manager cache to observe the pause annotation")

		// Delete a NetworkPolicy
		np := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "allow-dns-and-api",
				Namespace: mgh.Namespace,
			},
		}
		err = runtimeClient.Delete(ctx, np)
		Expect(err).To(Succeed())

		// Trigger reconciliation
		_, err = reconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: mgh.Namespace,
				Name:      mgh.Name,
			},
		})
		Expect(err).To(Succeed())

		// Verify NetworkPolicy is NOT recreated (remains deleted)
		Consistently(func() bool {
			err := runtimeClient.Get(ctx, types.NamespacedName{
				Name:      "allow-dns-and-api",
				Namespace: mgh.Namespace,
			}, np)
			return errors.IsNotFound(err)
		}, 3*time.Second, 100*time.Millisecond).Should(BeTrue())

		// Unpause MGH for cleanup
		mgh.Annotations = nil
		err = runtimeClient.Update(ctx, mgh)
		Expect(err).To(Succeed())
	})

	It("should not reconcile when MGH is being deleted", func() {
		// Get the current MGH
		err := runtimeClient.Get(ctx, client.ObjectKeyFromObject(mgh), mgh)
		Expect(err).To(Succeed())

		// Add finalizer to prevent immediate deletion
		mgh.Finalizers = []string{"test-finalizer"}
		err = runtimeClient.Update(ctx, mgh)
		Expect(err).To(Succeed())

		// Mark MGH for deletion
		err = runtimeClient.Delete(ctx, mgh)
		Expect(err).To(Succeed())

		// Verify MGH has deletion timestamp
		err = runtimeClient.Get(ctx, client.ObjectKeyFromObject(mgh), mgh)
		Expect(err).To(Succeed())
		Expect(mgh.DeletionTimestamp).NotTo(BeNil())

		// Trigger reconciliation
		result, err := reconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: mgh.Namespace,
				Name:      mgh.Name,
			},
		})
		Expect(err).To(Succeed())
		Expect(result.Requeue).To(BeFalse())

		// Remove finalizer to allow deletion
		mgh.Finalizers = nil
		err = runtimeClient.Update(ctx, mgh)
		Expect(err).To(Succeed())
	})

	AfterAll(func() {
		Eventually(func() error {
			if err := testutils.DeleteMgh(ctx, runtimeClient, mgh); err != nil {
				return err
			}
			return deleteNamespace(namespace)
		}, 30*time.Second, 100*time.Millisecond).ShouldNot(HaveOccurred())
	})
})
