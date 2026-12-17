/*
Copyright 2026.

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

package metrics

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/server/dynamiccertificates"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const (
	// DefaultMetricsBindAddress is the default HTTPS bind address for operator metrics.
	DefaultMetricsBindAddress = ":8443"
	// DefaultMetricsCertDir is the default directory where OpenShift service-ca mounts
	// the operator metrics serving certificate and private key.
	DefaultMetricsCertDir = "/tmp/k8s-metrics-server/serving-certs"
	// DefaultMetricsCertName is the serving TLS certificate filename.
	DefaultMetricsCertName = "tls.crt"
	// DefaultMetricsKeyName is the serving TLS private key filename.
	DefaultMetricsKeyName = "tls.key"

	// ClientCAConfigMapNamespace is the namespace of the cluster client CA ConfigMap.
	ClientCAConfigMapNamespace = metav1.NamespaceSystem
	// ClientCAConfigMapName is the ConfigMap containing the kube-apiserver client CA bundle
	// used to sign OpenShift platform Prometheus's metrics client certificate.
	ClientCAConfigMapName = "extension-apiserver-authentication"
	// ClientCAConfigMapKey is the ConfigMap data key holding the PEM-encoded client CA bundle.
	ClientCAConfigMapKey = "client-ca-file"

	// PrometheusK8sCommonName is the x509 Subject CommonName presented by OpenShift
	// platform Prometheus when scraping via scrapeClass: tls-client-certificate-auth.
	PrometheusK8sCommonName = "system:serviceaccount:openshift-monitoring:prometheus-k8s"
)

// ServerTLSConfig holds settings for configuring the operator's native HTTPS metrics server
// with OpenShift service-ca serving certs and mTLS client-certificate authentication.
type ServerTLSConfig struct {
	BindAddress       string
	CertDir           string
	CertName          string
	KeyName           string
	ClientCANamespace string
	ClientCAName      string
	ClientCAKey       string
	AllowedClientCN   string
	// TLSProfileFunc applies the cluster APIServer TLS security profile (MinVersion, CipherSuites).
	TLSProfileFunc func(*tls.Config)
	// KubeClient watches the client-CA ConfigMap for live CA rotation when serving certs are present.
	KubeClient kubernetes.Interface
	// ClientCAProvider optionally overrides the ConfigMap-backed dynamic CA provider (e.g. in tests).
	ClientCAProvider dynamiccertificates.CAContentProvider
	// InsecureLoopback is a development-only mode that serves metrics over self-signed HTTPS
	// without client-certificate authentication. It requires a loopback IP BindAddress.
	InsecureLoopback bool
}

// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch

// BuildMetricsServerOptions builds controller-runtime metrics server options for native HTTPS.
//
// The serving cert and key must exist in CertDir (provisioned on OpenShift via the
// service.beta.openshift.io/serving-cert-secret-name Service annotation). The server then enables:
//   - Live-reloaded serving certificates via controller-runtime's built-in certwatcher.
//   - Mutual TLS client-certificate verification against the dynamically reloaded client CA
//     bundle from kube-system/extension-apiserver-authentication (client-ca-file).
//   - Authorization restricting /metrics scrapes to AllowedClientCN (defaulting to
//     system:serviceaccount:openshift-monitoring:prometheus-k8s).
//
// It fails closed: when either file is missing it returns an error instead of serving
// metrics without client authentication. Metrics can be disabled with BindAddress "0".
// Unauthenticated serving is only available through the explicit InsecureLoopback
// development mode, which is restricted to a loopback IP bind address.
func BuildMetricsServerOptions(cfg ServerTLSConfig) (metricsserver.Options, manager.Runnable, error) {
	if cfg.BindAddress == "0" {
		return metricsserver.Options{BindAddress: "0"}, nil, nil
	}
	if cfg.BindAddress == "" {
		cfg.BindAddress = DefaultMetricsBindAddress
	}
	if cfg.CertName == "" {
		cfg.CertName = DefaultMetricsCertName
	}
	if cfg.KeyName == "" {
		cfg.KeyName = DefaultMetricsKeyName
	}
	if cfg.ClientCANamespace == "" {
		cfg.ClientCANamespace = ClientCAConfigMapNamespace
	}
	if cfg.ClientCAName == "" {
		cfg.ClientCAName = ClientCAConfigMapName
	}
	if cfg.ClientCAKey == "" {
		cfg.ClientCAKey = ClientCAConfigMapKey
	}
	if cfg.AllowedClientCN == "" {
		cfg.AllowedClientCN = PrometheusK8sCommonName
	}

	opts := metricsserver.Options{
		BindAddress:   cfg.BindAddress,
		SecureServing: true,
	}
	if cfg.TLSProfileFunc != nil {
		opts.TLSOpts = append(opts.TLSOpts, cfg.TLSProfileFunc)
	}

	if cfg.InsecureLoopback {
		if err := requireLoopbackBindAddress(cfg.BindAddress); err != nil {
			return metricsserver.Options{}, nil, err
		}
		log.Warnf("serving metrics on %s over self-signed HTTPS WITHOUT client-certificate authentication "+
			"(development mode)", cfg.BindAddress)
		return opts, nil, nil
	}

	certExists, keyExists, err := servingCertFilesExist(cfg.CertDir, cfg.CertName, cfg.KeyName)
	if err != nil {
		return metricsserver.Options{}, nil, err
	}
	if !certExists || !keyExists {
		return metricsserver.Options{}, nil, fmt.Errorf(
			"metrics serving certificate pair not found in %q (%s exists=%t, %s exists=%t): refusing to serve "+
				"metrics without client-certificate authentication; mount the serving certificate, disable metrics "+
				"with --metrics-bind-address=0, or use --metrics-insecure-loopback with a loopback bind address "+
				"for local development",
			cfg.CertDir, cfg.CertName, certExists, cfg.KeyName, keyExists,
		)
	}

	caProvider := cfg.ClientCAProvider
	var runnable manager.Runnable
	if caProvider == nil {
		if cfg.KubeClient == nil {
			return metricsserver.Options{}, nil, fmt.Errorf("kubeClient is required to watch metrics client CA ConfigMap")
		}
		caController, err := dynamiccertificates.NewDynamicCAFromConfigMapController(
			"metrics-client-ca",
			cfg.ClientCANamespace,
			cfg.ClientCAName,
			cfg.ClientCAKey,
			cfg.KubeClient,
		)
		if err != nil {
			return metricsserver.Options{}, nil, fmt.Errorf("failed to create metrics client CA controller: %w", err)
		}
		caProvider = caController
		runnable = &nonLeaderRunnable{
			run: func(ctx context.Context) error {
				caController.Run(ctx, 1)
				return nil
			},
		}
	}

	opts.CertDir = cfg.CertDir
	opts.CertName = cfg.CertName
	opts.KeyName = cfg.KeyName
	opts.TLSOpts = append(opts.TLSOpts, newMTLSTLSOpt(caProvider))
	opts.FilterProvider = newClientCertAuthFilterProvider(cfg.AllowedClientCN)

	log.Infof("configured native HTTPS metrics server with mTLS client-cert auth "+
		"(certDir=%q, clientCA=%s/%s[%s], allowedCN=%q)",
		cfg.CertDir, cfg.ClientCANamespace, cfg.ClientCAName, cfg.ClientCAKey, cfg.AllowedClientCN)

	return opts, runnable, nil
}

// requireLoopbackBindAddress accepts only an explicit loopback IP host, such as
// 127.0.0.1:8443 or [::1]:8443, so the unauthenticated development mode is never
// reachable from outside the pod or host.
func requireLoopbackBindAddress(bindAddress string) error {
	host, _, err := net.SplitHostPort(bindAddress)
	if err != nil {
		return fmt.Errorf("invalid metrics bind address %q: %w", bindAddress, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("insecure metrics mode requires a loopback IP bind address (for example 127.0.0.1:8443), "+
			"got %q", bindAddress)
	}
	return nil
}

func servingCertFilesExist(certDir, certName, keyName string) (bool, bool, error) {
	if certDir == "" {
		return false, false, nil
	}
	certExists, err := regularFileExists(filepath.Join(certDir, certName))
	if err != nil {
		return false, false, err
	}
	keyExists, err := regularFileExists(filepath.Join(certDir, keyName))
	if err != nil {
		return false, false, err
	}
	return certExists, keyExists, nil
}

func regularFileExists(path string) (bool, error) {
	info, err := os.Stat(path)
	if err == nil {
		if info.IsDir() {
			return false, fmt.Errorf("expected file at %q, found directory", path)
		}
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("failed to stat %q: %w", path, err)
}

func newMTLSTLSOpt(caProvider dynamiccertificates.CAContentProvider) func(*tls.Config) {
	return func(c *tls.Config) {
		// Require client certs on the base config so the server never fails open.
		c.ClientAuth = tls.RequireAndVerifyClientCert
		c.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
			verifyOpts, ok := caProvider.VerifyOptions()
			if !ok || verifyOpts.Roots == nil {
				return nil, fmt.Errorf("metrics client CA bundle not yet available")
			}
			// Clone the base TLS config so each handshake inherits serving certs
			// (including certwatcher GetCertificate), MinVersion, CipherSuites,
			// and NextProtos while reading the latest dynamically reloaded ClientCAs.
			cloned := c.Clone()
			cloned.GetConfigForClient = nil
			cloned.ClientAuth = tls.RequireAndVerifyClientCert
			cloned.ClientCAs = verifyOpts.Roots
			return cloned, nil
		}
	}
}

func newClientCertAuthFilterProvider(
	allowedClientCN string,
) func(*rest.Config, *http.Client) (metricsserver.Filter, error) {
	return func(_ *rest.Config, _ *http.Client) (metricsserver.Filter, error) {
		return func(_ logr.Logger, handler http.Handler) (http.Handler, error) {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
					http.Error(w, "client certificate required", http.StatusUnauthorized)
					return
				}
				if r.TLS.PeerCertificates[0].Subject.CommonName != allowedClientCN {
					http.Error(w, "metrics access denied", http.StatusForbidden)
					return
				}
				handler.ServeHTTP(w, r)
			}), nil
		}, nil
	}
}

type nonLeaderRunnable struct {
	run func(ctx context.Context) error
}

var (
	_ manager.Runnable               = (*nonLeaderRunnable)(nil)
	_ manager.LeaderElectionRunnable = (*nonLeaderRunnable)(nil)
)

func (r *nonLeaderRunnable) Start(ctx context.Context) error {
	return r.run(ctx)
}

func (r *nonLeaderRunnable) NeedLeaderElection() bool {
	return false
}
