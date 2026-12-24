package main

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/client-go/rest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func TestMetricsServerAuth(t *testing.T) {
	// The fake API server authenticates any token as a user of the same name, and only authorizes "prometheus".
	mux := http.NewServeMux()
	mux.HandleFunc("POST /apis/authentication.k8s.io/v1/tokenreviews", func(w http.ResponseWriter, r *http.Request) {
		review := &authenticationv1.TokenReview{}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(review))
		review.Status.Authenticated = true
		review.Status.User.Username = review.Spec.Token
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(review))
	})
	mux.HandleFunc("POST /apis/authorization.k8s.io/v1/subjectaccessreviews", func(w http.ResponseWriter, r *http.Request) {
		review := &authorizationv1.SubjectAccessReview{}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(review))
		assert.Equal(t, &authorizationv1.NonResourceAttributes{Verb: "get", Path: "/metrics"},
			review.Spec.NonResourceAttributes)
		review.Status.Allowed = review.Spec.User == "prometheus"
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(review))
	})
	api := httptest.NewServer(mux)
	defer api.Close()

	server, err := metricsserver.NewServer(metricsServerOptions("127.0.0.1:0", func(*tls.Config) {}),
		&rest.Config{Host: api.URL}, api.Client())
	require.NoError(t, err)
	go func() { assert.NoError(t, server.Start(t.Context())) }()
	bindAddr := server.(interface{ GetBindAddr() string }).GetBindAddr
	require.Eventually(t, func() bool { return bindAddr() != "" }, 5*time.Second, 10*time.Millisecond)

	httpsClient := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // #nosec G402 -- self-signed test certificate
	}}
	for token, want := range map[string]int{
		"":           http.StatusUnauthorized,
		"stranger":   http.StatusForbidden,
		"prometheus": http.StatusOK,
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+bindAddr()+"/metrics", nil)
		require.NoError(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := httpsClient.Do(req)
		require.NoError(t, err)
		assert.NoError(t, resp.Body.Close())
		assert.Equal(t, want, resp.StatusCode, "token %q", token)
	}
}
