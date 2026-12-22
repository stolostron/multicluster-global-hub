package operator

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/stolostron/multicluster-global-hub/operator/pkg/config"
	operatormetrics "github.com/stolostron/multicluster-global-hub/operator/pkg/metrics"
)

// The ServiceMonitor CRD isn't installed in this suite.
var _ = It("keeps the manager running without the ServiceMonitor CRD", func() {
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
	stop()
	Eventually(done, 10*time.Second).Should(Receive(BeNil()))
})
