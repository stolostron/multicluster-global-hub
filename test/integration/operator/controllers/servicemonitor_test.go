package controllers

import (
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	promv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	"github.com/stolostron/multicluster-global-hub/operator/pkg/config"
	operatormetrics "github.com/stolostron/multicluster-global-hub/operator/pkg/metrics"
)

// No MulticlusterGlobalHub is created here, the ServiceMonitor must not depend on it.
var _ = Describe("operator servicemonitor", Ordered, func() {
	const (
		namespace       = "operator-servicemonitor"
		monitoringLabel = "openshift.io/cluster-monitoring"
	)
	var (
		service *corev1.Service
		ns      = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: namespace, Labels: map[string]string{"kept": "yes"},
		}}
		sm = &promv1.ServiceMonitor{ObjectMeta: metav1.ObjectMeta{
			Name: "multicluster-global-hub-operator-metrics-monitor", Namespace: namespace,
		}}
	)

	expectReconciled := func(g Gomega) {
		g.Expect(runtimeClient.Get(ctx, client.ObjectKeyFromObject(ns), ns)).To(Succeed())
		g.Expect(ns.Labels).To(And(HaveKeyWithValue(monitoringLabel, "true"), HaveKeyWithValue("kept", "yes")))

		current := &promv1.ServiceMonitor{}
		g.Expect(runtimeClient.Get(ctx, client.ObjectKeyFromObject(sm), current)).To(Succeed())
		g.Expect(current.DeletionTimestamp).To(BeNil())
		g.Expect(metav1.IsControlledBy(current, service)).To(BeTrue())
		g.Expect(current.OwnerReferences[0].BlockOwnerDeletion).To(HaveValue(BeFalse()))
		g.Expect(current.Spec.NamespaceSelector.MatchNames).To(ConsistOf(namespace))
		g.Expect(service.Labels).To(HaveKeyWithValue("name", current.Spec.Selector.MatchLabels["name"]))
		g.Expect(current.Spec.Endpoints).To(HaveLen(1))
		g.Expect(current.Spec.Endpoints[0].Port).To(Equal(service.Spec.Ports[0].Name))
		tlsConfig := current.Spec.Endpoints[0].TLSConfig
		g.Expect(tlsConfig.ServerName).To(HaveValue(Equal(service.Name + "." + namespace + ".svc")))
		g.Expect(tlsConfig.CAFile).NotTo(BeEmpty())
		g.Expect(tlsConfig.InsecureSkipVerify).To(BeNil())
		sm = current
	}

	BeforeAll(func() {
		// the shipped manifest, to verify that the operator cache selects it
		data, err := os.ReadFile("../../../../operator/config/rbac/metrics_service.yaml")
		Expect(err).NotTo(HaveOccurred())
		service = &corev1.Service{}
		Expect(yaml.UnmarshalStrict(data, service)).To(Succeed())
		service.Namespace = namespace

		Expect(runtimeClient.Create(ctx, ns)).To(Succeed())
		Expect(runtimeClient.Create(ctx, service)).To(Succeed())

		// the cache is scoped to the operator namespace
		original := os.Getenv("POD_NAMESPACE")
		Expect(os.Setenv("POD_NAMESPACE", namespace)).To(Succeed())
		DeferCleanup(os.Setenv, "POD_NAMESPACE", original)
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:   config.GetRuntimeScheme(),
			Metrics:  metricsserver.Options{BindAddress: "0"},
			NewCache: config.InitCache,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(operatormetrics.AddServiceMonitorController(mgr, namespace)).To(Succeed())
		go func() {
			defer GinkgoRecover()
			Expect(mgr.Start(ctx)).To(Succeed())
		}()
	})

	BeforeEach(func() {
		Eventually(expectReconciled, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("recreates the deleted servicemonitor", func() {
		uid := sm.UID
		Expect(runtimeClient.Delete(ctx, sm)).To(Succeed())
		Eventually(expectReconciled, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(sm.UID).NotTo(Equal(uid))
	})

	It("repairs the edited servicemonitor", func() {
		edited := sm.DeepCopy()
		edited.OwnerReferences = nil
		edited.Spec.Endpoints[0].Port = "other"
		edited.Spec.Endpoints[0].TLSConfig.ServerName = new("other")
		Expect(runtimeClient.Update(ctx, edited)).To(Succeed())
		Eventually(expectReconciled, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("restores the namespace label without further changes", func() {
		delete(ns.Labels, monitoringLabel)
		Expect(runtimeClient.Update(ctx, ns)).To(Succeed())
		Eventually(expectReconciled, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		resourceVersion := sm.ResourceVersion
		Consistently(func(g Gomega) {
			expectReconciled(g)
			g.Expect(sm.ResourceVersion).To(Equal(resourceVersion))
		}, time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("doesn't take over a servicemonitor controlled by something else", func() {
		foreign := sm.DeepCopy()
		foreign.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "Deployment", Name: "other", UID: "other", Controller: new(true),
		}}
		foreign.Spec.Endpoints[0].Port = "other"
		Expect(runtimeClient.Update(ctx, foreign)).To(Succeed())
		DeferCleanup(func() { Expect(runtimeClient.Delete(ctx, foreign)).To(Succeed()) })
		Consistently(func(g Gomega) {
			current := &promv1.ServiceMonitor{}
			g.Expect(runtimeClient.Get(ctx, client.ObjectKeyFromObject(sm), current)).To(Succeed())
			g.Expect(current.ResourceVersion).To(Equal(foreign.ResourceVersion))
		}, 2*time.Second, 100*time.Millisecond).Should(Succeed())
	})
})
