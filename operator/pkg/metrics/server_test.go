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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const testMetricsServiceFQDN = "multicluster-global-hub-operator-metrics-service.multicluster-global-hub.svc"

type testCA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
}

func newTestCA(t *testing.T, cn string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return &testCA{
		cert:    cert,
		key:     key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

func (ca *testCA) issueCert(
	t *testing.T,
	cn string,
	dnsNames []string,
	ips []net.IP,
	extKeyUsages []x509.ExtKeyUsage,
) (certPEM, keyPEM []byte, pair tls.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  extKeyUsages,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err = tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	return certPEM, keyPEM, pair
}

func writeCertPair(t *testing.T, dir string, certPEM, keyPEM []byte) {
	t.Helper()
	// Write via temp files + rename so certwatcher observes atomic updates cleanly.
	tmpCert := filepath.Join(dir, ".tls.crt.tmp")
	tmpKey := filepath.Join(dir, ".tls.key.tmp")
	require.NoError(t, os.WriteFile(tmpCert, certPEM, 0o600))
	require.NoError(t, os.WriteFile(tmpKey, keyPEM, 0o600))
	require.NoError(t, os.Rename(tmpCert, filepath.Join(dir, DefaultMetricsCertName)))
	require.NoError(t, os.Rename(tmpKey, filepath.Join(dir, DefaultMetricsKeyName)))
}

func freeLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func newHTTPSClient(t *testing.T, serverCA *testCA, clientCert *tls.Certificate, forceHTTP2 bool) *http.Client {
	t.Helper()
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: testMetricsServiceFQDN,
	}
	if serverCA != nil {
		pool := x509.NewCertPool()
		require.True(t, pool.AppendCertsFromPEM(serverCA.certPEM))
		tlsCfg.RootCAs = pool
	} else {
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // used only for self-signed fallback test
	}
	if clientCert != nil {
		tlsCfg.Certificates = []tls.Certificate{*clientCert}
	}
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig:   tlsCfg,
			ForceAttemptHTTP2: forceHTTP2,
			DisableKeepAlives: true,
		},
	}
}

func startMetricsServer(
	t *testing.T,
	ctx context.Context,
	opts metricsserver.Options,
	runnable interface{ Start(context.Context) error },
) string {
	t.Helper()
	srv, err := metricsserver.NewServer(opts, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, srv)

	if runnable != nil {
		go func() {
			_ = runnable.Start(ctx)
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start(ctx)
	}()

	// Wait until the TCP port is accepting connections.
	require.Eventually(t, func() bool {
		conn, dialErr := net.DialTimeout("tcp", opts.BindAddress, 100*time.Millisecond)
		if dialErr != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 5*time.Second, 25*time.Millisecond, "metrics server did not start listening on %s", opts.BindAddress)

	t.Cleanup(func() {
		select {
		case startErr := <-errCh:
			assert.NoError(t, startErr)
		case <-time.After(5 * time.Second):
			t.Errorf("metrics server did not shut down within timeout")
		}
	})

	return "https://" + opts.BindAddress + "/metrics"
}

func TestBuildMetricsServerOptions_MTLSAuthAndDynamicReload(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Provision serving cert signed by serviceCA1.
	certDir := t.TempDir()
	serviceCA1 := newTestCA(t, "service-ca-1")
	srvCert1, srvKey1, _ := serviceCA1.issueCert(
		t,
		testMetricsServiceFQDN,
		[]string{testMetricsServiceFQDN},
		[]net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	)
	writeCertPair(t, certDir, srvCert1, srvKey1)

	// Provision client CAs and client certificates.
	clientCA1 := newTestCA(t, "kube-apiserver-client-ca-1")
	clientCA2 := newTestCA(t, "kube-apiserver-client-ca-2")
	untrustedCA := newTestCA(t, "untrusted-ca")

	_, _, promClientCertCA1 := clientCA1.issueCert(
		t, PrometheusK8sCommonName, nil, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	)
	_, _, wrongCNClientCertCA1 := clientCA1.issueCert(
		t, "system:serviceaccount:other-ns:other-sa", nil, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	)
	_, _, untrustedClientCert := untrustedCA.issueCert(
		t, PrometheusK8sCommonName, nil, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	)
	_, _, promClientCertCA2 := clientCA2.issueCert(
		t, PrometheusK8sCommonName, nil, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	)

	// Seed kube-system/extension-apiserver-authentication with clientCA1.
	kubeClient := fake.NewClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ClientCAConfigMapNamespace,
			Name:      ClientCAConfigMapName,
		},
		Data: map[string]string{
			ClientCAConfigMapKey: string(clientCA1.certPEM),
		},
	})

	addr := freeLocalAddr(t)
	opts, runnable, err := BuildMetricsServerOptions(ServerTLSConfig{
		BindAddress: addr,
		CertDir:     certDir,
		KubeClient:  kubeClient,
		TLSProfileFunc: func(cfg *tls.Config) {
			cfg.MinVersion = tls.VersionTLS12
		},
	})
	require.NoError(t, err)
	require.NotNil(t, runnable)
	require.True(t, opts.SecureServing)

	// Verify the client-CA runnable does not require leader election.
	leaderAware, ok := runnable.(interface{ NeedLeaderElection() bool })
	require.True(t, ok)
	assert.False(t, leaderAware.NeedLeaderElection())

	metricsURL := startMetricsServer(t, ctx, opts, runnable)

	// 1. Valid client cert signed by clientCA1 with Prometheus CN is accepted over HTTP/1.1 and
	// HTTP/2. HTTP/2 is intended: controller-runtime's metrics server advertises "h2" via ALPN
	// and the TLS profile options do not change NextProtos; HTTP/1.1 clients fall back.
	validClientHTTP1 := newHTTPSClient(t, serviceCA1, &promClientCertCA1, false)
	require.Eventually(t, func() bool {
		resp, reqErr := validClientHTTP1.Get(metricsURL)
		if reqErr != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		body, readErr := io.ReadAll(resp.Body)
		return readErr == nil && resp.StatusCode == http.StatusOK && resp.ProtoMajor == 1 && len(body) > 0
	}, 5*time.Second, 50*time.Millisecond, "expected 200 OK over HTTP/1.1 with valid prometheus-k8s client cert")

	validClientHTTP2 := newHTTPSClient(t, serviceCA1, &promClientCertCA1, true)
	resp, err := validClientHTTP2.Get(metricsURL)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 2, resp.ProtoMajor, "metrics server must negotiate HTTP/2 when the client offers h2")
	assert.Contains(t, string(body), "# HELP ")

	// 2. Missing client cert is rejected at TLS handshake.
	noCertClient := newHTTPSClient(t, serviceCA1, nil, false)
	resp, err = noCertClient.Get(metricsURL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err, "request without client certificate must be rejected")

	// 3. Untrusted client cert (even with matching CN) is rejected at TLS handshake.
	untrustedClient := newHTTPSClient(t, serviceCA1, &untrustedClientCert, false)
	resp, err = untrustedClient.Get(metricsURL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err, "request with untrusted client CA must be rejected")

	// 4. Trusted CA cert with wrong Subject CN is rejected with 403 Forbidden.
	wrongCNClient := newHTTPSClient(t, serviceCA1, &wrongCNClientCertCA1, false)
	resp, err = wrongCNClient.Get(metricsURL)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	// 5. Client signed by clientCA2 is rejected BEFORE CA rotation.
	ca2Client := newHTTPSClient(t, serviceCA1, &promClientCertCA2, false)
	resp, err = ca2Client.Get(metricsURL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err, "clientCA2 cert must be rejected before CA rotation")

	// 6. Rotate client CA ConfigMap to clientCA2 while serving concurrent scrapes (race safety).
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := newHTTPSClient(t, serviceCA1, &promClientCertCA1, false)
			for range 5 {
				r, reqErr := c.Get(metricsURL)
				if reqErr == nil {
					_, _ = io.Copy(io.Discard, r.Body)
					_ = r.Body.Close()
				}
			}
		}()
	}

	_, err = kubeClient.CoreV1().ConfigMaps(ClientCAConfigMapNamespace).Update(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ClientCAConfigMapNamespace,
			Name:      ClientCAConfigMapName,
		},
		Data: map[string]string{
			ClientCAConfigMapKey: string(clientCA2.certPEM),
		},
	}, metav1.UpdateOptions{})
	require.NoError(t, err)
	wg.Wait()

	// After CA rotation, clientCA2 is accepted and clientCA1 is rejected.
	require.Eventually(t, func() bool {
		r, reqErr := ca2Client.Get(metricsURL)
		if reqErr != nil {
			return false
		}
		defer func() { _ = r.Body.Close() }()
		return r.StatusCode == http.StatusOK
	}, 5*time.Second, 50*time.Millisecond, "clientCA2 cert must be accepted after ConfigMap CA rotation")

	resp, err = validClientHTTP1.Get(metricsURL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err, "clientCA1 cert must be rejected after rotation to clientCA2")

	// 7. Rotate serving certificate on disk to serviceCA2 and verify live certwatcher reload.
	serviceCA2 := newTestCA(t, "service-ca-2")
	srvCert2, srvKey2, _ := serviceCA2.issueCert(
		t,
		testMetricsServiceFQDN,
		[]string{testMetricsServiceFQDN},
		[]net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	)
	writeCertPair(t, certDir, srvCert2, srvKey2)

	rotatedServerClient := newHTTPSClient(t, serviceCA2, &promClientCertCA2, false)
	require.Eventually(t, func() bool {
		r, reqErr := rotatedServerClient.Get(metricsURL)
		if reqErr != nil {
			return false
		}
		defer func() { _ = r.Body.Close() }()
		return r.StatusCode == http.StatusOK
	}, 5*time.Second, 50*time.Millisecond, "rotated serving cert signed by serviceCA2 must be served without restart")
}

func TestBuildMetricsServerOptions_FailsClosedWhenClientCAUnavailable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	certDir := t.TempDir()
	serviceCA := newTestCA(t, "service-ca")
	srvCert, srvKey, _ := serviceCA.issueCert(
		t,
		testMetricsServiceFQDN,
		[]string{testMetricsServiceFQDN},
		[]net.IP{net.ParseIP("127.0.0.1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	)
	writeCertPair(t, certDir, srvCert, srvKey)

	clientCA := newTestCA(t, "client-ca")
	_, _, clientCert := clientCA.issueCert(
		t, PrometheusK8sCommonName, nil, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	)

	// Empty kube client: extension-apiserver-authentication ConfigMap does not exist.
	kubeClient := fake.NewClientset()
	addr := freeLocalAddr(t)
	opts, runnable, err := BuildMetricsServerOptions(ServerTLSConfig{
		BindAddress: addr,
		CertDir:     certDir,
		KubeClient:  kubeClient,
	})
	require.NoError(t, err)
	metricsURL := startMetricsServer(t, ctx, opts, runnable)

	c := newHTTPSClient(t, serviceCA, &clientCert, false)
	resp, err := c.Get(metricsURL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err, "server must fail closed when client CA bundle is unavailable")
}

func TestBuildMetricsServerOptions_FailsClosedWhenServingCertsAbsent(t *testing.T) {
	tests := []struct {
		name    string
		certDir func(t *testing.T) string
	}{
		{name: "empty cert dir", certDir: func(t *testing.T) string { return t.TempDir() }},
		{name: "missing cert dir", certDir: func(t *testing.T) string {
			return filepath.Join(t.TempDir(), "does-not-exist")
		}},
		{name: "no cert dir configured", certDir: func(*testing.T) string { return "" }},
		{name: "secret without the expected keys", certDir: func(t *testing.T) string {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.crt"), []byte("unrelated"), 0o600))
			return dir
		}},
		{name: "cert without key", certDir: func(t *testing.T) string {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, DefaultMetricsCertName), []byte("cert-only"), 0o600))
			return dir
		}},
		{name: "key without cert", certDir: func(t *testing.T) string {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, DefaultMetricsKeyName), []byte("key-only"), 0o600))
			return dir
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr := freeLocalAddr(t)
			opts, runnable, err := BuildMetricsServerOptions(ServerTLSConfig{
				BindAddress: addr,
				CertDir:     tt.certDir(t),
				KubeClient:  fake.NewClientset(),
			})
			require.Error(t, err, "metrics must not be served without client-certificate auth")
			assert.Contains(t, err.Error(), "refusing to serve metrics without client-certificate authentication")
			assert.Nil(t, runnable)
			assert.Empty(t, opts.BindAddress)

			// Nothing listens, so no anonymous request can be answered.
			conn, dialErr := net.DialTimeout("tcp", addr, 200*time.Millisecond)
			if dialErr == nil {
				_ = conn.Close()
			}
			require.Error(t, dialErr)
		})
	}
}

func TestBuildMetricsServerOptions_InsecureLoopbackDevMode(t *testing.T) {
	t.Run("serves anonymous HTTPS only on an explicit loopback IP", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		addr := freeLocalAddr(t) // 127.0.0.1:<port>
		opts, runnable, err := BuildMetricsServerOptions(ServerTLSConfig{
			BindAddress:      addr,
			CertDir:          t.TempDir(),
			InsecureLoopback: true,
		})
		require.NoError(t, err)
		assert.Nil(t, runnable)
		assert.True(t, opts.SecureServing)
		assert.Nil(t, opts.FilterProvider)

		metricsURL := startMetricsServer(t, ctx, opts, nil)
		resp, err := newHTTPSClient(t, nil, nil, false).Get(metricsURL)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	for _, bindAddress := range []string{":8443", "0.0.0.0:8443", "[::]:8443", "10.0.0.1:8443", "localhost:8443"} {
		t.Run("rejects non-loopback bind address "+bindAddress, func(t *testing.T) {
			_, _, err := BuildMetricsServerOptions(ServerTLSConfig{
				BindAddress:      bindAddress,
				InsecureLoopback: true,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "requires a loopback IP bind address")
		})
	}

	t.Run("accepts IPv6 loopback", func(t *testing.T) {
		_, _, err := BuildMetricsServerOptions(ServerTLSConfig{
			BindAddress:      "[::1]:8443",
			InsecureLoopback: true,
		})
		require.NoError(t, err)
	})
}

func TestBuildMetricsServerOptions_ValidationErrorsAndDisabled(t *testing.T) {
	t.Run("disabled metrics server", func(t *testing.T) {
		opts, runnable, err := BuildMetricsServerOptions(ServerTLSConfig{BindAddress: "0"})
		require.NoError(t, err)
		assert.Equal(t, "0", opts.BindAddress)
		assert.False(t, opts.SecureServing)
		assert.Nil(t, runnable)
	})

	t.Run("missing kubeClient with serving certs returns error", func(t *testing.T) {
		dir := t.TempDir()
		ca := newTestCA(t, "ca")
		certPEM, keyPEM, _ := ca.issueCert(t, "localhost", []string{"localhost"}, nil,
			[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		writeCertPair(t, dir, certPEM, keyPEM)
		_, _, err := BuildMetricsServerOptions(ServerTLSConfig{
			BindAddress: ":8443",
			CertDir:     dir,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "kubeClient is required")
	})
}
