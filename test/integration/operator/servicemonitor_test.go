package operator

import (
	"context"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	promv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	"github.com/stolostron/multicluster-global-hub/operator/pkg/config"
	operatormetrics "github.com/stolostron/multicluster-global-hub/operator/pkg/metrics"
)

// The ServiceMonitor CRD isn't installed in this suite.
var _ = It("creates the servicemonitor once the ServiceMonitor CRD is installed", func() {
	// the cache is scoped to the operator namespace, and other specs change it
	original := os.Getenv("POD_NAMESPACE")
	Expect(os.Setenv("POD_NAMESPACE", testNamespace)).To(Succeed())
	DeferCleanup(os.Setenv, "POD_NAMESPACE", original)

	const cacheSyncTimeout = time.Second
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     config.GetRuntimeScheme(),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		NewCache:   config.InitCache,
		Controller: ctrlconfig.Controller{CacheSyncTimeout: cacheSyncTimeout},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(operatormetrics.AddServiceMonitorController(mgr, testNamespace)).To(Succeed())

	mgrCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- mgr.Start(mgrCtx) }()
	Consistently(done, 3*cacheSyncTimeout).ShouldNot(Receive())

	data, err := os.ReadFile("../../../operator/config/rbac/metrics_service.yaml")
	Expect(err).NotTo(HaveOccurred())
	service := &corev1.Service{}
	Expect(yaml.UnmarshalStrict(data, service)).To(Succeed())
	service.Namespace = testNamespace
	Expect(runtimeClient.Create(ctx, service)).To(Succeed())
	DeferCleanup(func() { Expect(runtimeClient.Delete(ctx, service)).To(Succeed()) })

	crds := envtest.CRDInstallOptions{
		Paths:              []string{"../../manifest/crd/0000_04_monitoring.coreos.com_servicemonitors.crd.yaml"},
		ErrorIfPathMissing: true,
	}
	_, err = envtest.InstallCRDs(cfg, crds)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { Expect(envtest.UninstallCRDs(cfg, crds)).To(Succeed()) })

	Eventually(func() error {
		return runtimeClient.Get(ctx, types.NamespacedName{
			Namespace: testNamespace, Name: "multicluster-global-hub-operator-metrics-monitor",
		}, &promv1.ServiceMonitor{})
	}, 30*time.Second, 100*time.Millisecond).Should(Succeed())
	Expect(done).NotTo(Receive())

	stop()
	Eventually(done, 10*time.Second).Should(Receive(BeNil()))
})
