/*
Copyright 2022.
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
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	addonapi "github.com/stolostron/klusterlet-addon-controller/pkg/apis"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	clusterv1beta1 "open-cluster-management.io/api/cluster/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	migrationv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/migration/v1alpha1"
	globalhubv1alpha1 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha1"
	globalhubv1alpha4 "github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	mgrwebhook "github.com/stolostron/multicluster-global-hub/operator/pkg/webhook"
	"github.com/stolostron/multicluster-global-hub/pkg/constants"
	"github.com/stolostron/multicluster-global-hub/pkg/utils"
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	cfg              *rest.Config
	testEnv          *envtest.Environment
	ctx              context.Context
	cancel           context.CancelFunc
	c                client.Client
	localClusterName = "renamed-local-cluster"

	// guardRequests records every request for a global hub kind that reached the webhook
	// server, so tests can prove the namespaceSelector keeps operator-namespace requests away.
	guardRequests = &requestRecorder{}
)

// requestRecorder wraps the admission handler and records "Kind/namespace" for the guarded kinds.
type requestRecorder struct {
	mu    sync.Mutex
	inner admission.Handler
	seen  []string
}

func (r *requestRecorder) Handle(ctx context.Context, req admission.Request) admission.Response {
	switch req.Kind.Kind {
	case "MulticlusterGlobalHub", "MulticlusterGlobalHubAgent", "ManagedClusterMigration":
		r.mu.Lock()
		r.seen = append(r.seen, req.Kind.Kind+"/"+req.Namespace)
		r.mu.Unlock()
	}
	return r.inner.Handle(ctx, req)
}

func (r *requestRecorder) Seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.seen...)
}

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Controller Integration Suite")
}

var _ = BeforeSuite(func() {
	Expect(os.Setenv("POD_NAMESPACE", "default")).To(Succeed())
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	ctx, cancel = context.WithCancel(context.TODO())

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDInstallOptions: envtest.CRDInstallOptions{
			Paths: []string{
				filepath.Join("..", "..", "..", "manifest", "crd",
					"0000_00_cluster.open-cluster-management.io_managedclusters.crd.yaml"),
				filepath.Join("..", "..", "..", "manifest", "crd",
					"0000_00_agent.open-cluster-management.io_klusterletaddonconfigs_crd.yaml"),
				filepath.Join("..", "..", "..", "..", "operator", "config", "crd", "bases",
					"operator.open-cluster-management.io_multiclusterglobalhubs.yaml"),
				filepath.Join("..", "..", "..", "..", "operator", "config", "crd", "bases",
					"operator.open-cluster-management.io_multiclusterglobalhubagents.yaml"),
				filepath.Join("..", "..", "..", "..", "operator", "config", "crd", "bases",
					"global-hub.open-cluster-management.io_managedclustermigrations.yaml"),
			},
		},
		ErrorIfCRDPathMissing: true,
	}

	// we're initializing webhook here and not in webhook.go to also test the envtest install code via WebhookOptions
	initializeWebhookInEnvironment()

	var err error
	// cfg is defined in this file globally.
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	// add scheme
	err = clusterv1beta1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())
	err = addonapi.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())
	err = clusterv1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())
	Expect(globalhubv1alpha4.AddToScheme(scheme.Scheme)).To(Succeed())
	Expect(globalhubv1alpha1.AddToScheme(scheme.Scheme)).To(Succeed())
	Expect(migrationv1alpha1.AddToScheme(scheme.Scheme)).To(Succeed())

	m, err := manager.New(testEnv.Config, manager.Options{
		WebhookServer: webhook.NewServer(webhook.Options{
			Host:    testEnv.WebhookInstallOptions.LocalServingHost,
			Port:    testEnv.WebhookInstallOptions.LocalServingPort,
			CertDir: testEnv.WebhookInstallOptions.LocalServingCertDir,
		}),
		Scheme: scheme.Scheme,
		Metrics: metricsserver.Options{
			BindAddress: "0", // disable the metrics serving
		},
	}) // we need manager here just to leverage manager.SetFields
	Expect(err).NotTo(HaveOccurred())

	c, err = client.New(testEnv.Config, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())

	server := m.GetWebhookServer()
	guardRequests.inner = mgrwebhook.NewAdmissionHandler(m.GetClient(), m.GetScheme())
	server.Register("/mutating", &webhook.Admission{
		Handler: guardRequests,
	})

	ctx, cancel = context.WithCancel(context.Background())
	go func() {
		_ = m.Start(ctx)
	}()

	// create the renamed local cluster
	renamedLocalcluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: localClusterName,
			Labels: map[string]string{
				constants.LocalClusterName: "true",
			},
		},
	}
	err = c.Create(ctx, renamedLocalcluster, &client.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
})

var _ = AfterSuite(func() {
	if c != nil {
		err := c.Delete(ctx, &clusterv1.ManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name: localClusterName,
			},
		})
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
	}

	if cancel != nil {
		cancel()
	}
	if testEnv != nil {
		err := testEnv.Stop()
		// https://github.com/kubernetes-sigs/controller-runtime/issues/1571
		if err != nil {
			time.Sleep(4 * time.Second)
			_ = testEnv.Stop()
		}
	}
})

func initializeWebhookInEnvironment() {
	namespacedScopeV1 := admissionv1.NamespacedScope
	clusterScope := admissionv1.ClusterScope
	failedTypeV1 := admissionv1.Fail
	equivalentTypeV1 := admissionv1.Equivalent
	noSideEffectsV1 := admissionv1.SideEffectClassNone
	webhookPathV1 := "/mutating"
	testEnv.WebhookInstallOptions = envtest.WebhookInstallOptions{
		MutatingWebhooks: []*admissionv1.MutatingWebhookConfiguration{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "multicluster-global-hub-mutating",
				},
				Webhooks: []admissionv1.MutatingWebhook{
					{
						Name: "global-hub.open-cluster-management.io",
						Rules: []admissionv1.RuleWithOperations{
							{
								Operations: []admissionv1.OperationType{"CREATE", "UPDATE"},
								Rule: admissionv1.Rule{
									APIGroups:   []string{"agent.open-cluster-management.io"},
									APIVersions: []string{"v1"},
									Resources:   []string{"klusterletaddonconfigs"},
									Scope:       &namespacedScopeV1,
								},
							},
							{
								Operations: []admissionv1.OperationType{"CREATE", "UPDATE"},
								Rule: admissionv1.Rule{
									APIGroups:   []string{"cluster.open-cluster-management.io"},
									APIVersions: []string{"v1"},
									Resources:   []string{"managedclusters"},
									Scope:       &clusterScope,
								},
							},
						},
						FailurePolicy: &failedTypeV1,
						MatchPolicy:   &equivalentTypeV1,
						SideEffects:   &noSideEffectsV1,
						ClientConfig: admissionv1.WebhookClientConfig{
							Service: &admissionv1.ServiceReference{
								Name:      "multicluster-global-hub-mutator",
								Namespace: utils.GetDefaultNamespace(),
								Path:      &webhookPathV1,
							},
						},
						AdmissionReviewVersions: []string{"v1", "v1beta1"},
					},
					namespaceGuardWebhook(&webhookPathV1),
				},
			},
		},
	}
}

// namespaceGuardWebhook mirrors the namespace-guard entry rendered by the operator in
// operator/pkg/controllers/webhook/manifests/mutatingwebhookconfiguration.yaml (asserted by
// TestRenderedNamespaceGuard): CREATE only, fail closed, and excluding the operator namespace.
func namespaceGuardWebhook(path *string) admissionv1.MutatingWebhook {
	namespacedScope := admissionv1.NamespacedScope
	failClosed := admissionv1.Fail
	equivalent := admissionv1.Equivalent
	noSideEffects := admissionv1.SideEffectClassNone
	return admissionv1.MutatingWebhook{
		Name: "namespace-guard.global-hub.open-cluster-management.io",
		NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key:      "kubernetes.io/metadata.name",
			Operator: metav1.LabelSelectorOpNotIn,
			Values:   []string{utils.GetDefaultNamespace()},
		}}},
		Rules: []admissionv1.RuleWithOperations{
			{
				Operations: []admissionv1.OperationType{admissionv1.Create},
				Rule: admissionv1.Rule{
					APIGroups:   []string{"operator.open-cluster-management.io"},
					APIVersions: []string{"*"},
					Resources:   []string{"multiclusterglobalhubs", "multiclusterglobalhubagents"},
					Scope:       &namespacedScope,
				},
			},
			{
				Operations: []admissionv1.OperationType{admissionv1.Create},
				Rule: admissionv1.Rule{
					APIGroups:   []string{"global-hub.open-cluster-management.io"},
					APIVersions: []string{"*"},
					Resources:   []string{"managedclustermigrations"},
					Scope:       &namespacedScope,
				},
			},
		},
		FailurePolicy: &failClosed,
		MatchPolicy:   &equivalent,
		SideEffects:   &noSideEffects,
		ClientConfig: admissionv1.WebhookClientConfig{
			Service: &admissionv1.ServiceReference{
				Name:      "multicluster-global-hub-webhook",
				Namespace: utils.GetDefaultNamespace(),
				Path:      path,
			},
		},
		AdmissionReviewVersions: []string{"v1", "v1beta1"},
	}
}
