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
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	operatorconstants "github.com/stolostron/multicluster-global-hub/operator/pkg/constants"
)

const testMGHNamespace = "multicluster-global-hub"

func newHealthTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, v1alpha4.AddToScheme(s))
	return s
}

func newActiveRecorder(t *testing.T) (*HealthMetrics, *prometheus.Registry) {
	t.Helper()
	reg := prometheus.NewRegistry()
	hm := NewHealthMetrics(reg)
	hm.SetActive(true)
	return hm, reg
}

func pausedMGHWithoutStatus(name string) *v1alpha4.MulticlusterGlobalHub {
	return &v1alpha4.MulticlusterGlobalHub{ObjectMeta: metav1.ObjectMeta{
		Namespace:   testMGHNamespace,
		Name:        name,
		Annotations: map[string]string{operatorconstants.AnnotationMGHPause: "true"},
	}}
}

func readyValue(t *testing.T, reg prometheus.Gatherer) (float64, bool) {
	t.Helper()
	return gaugeValue(t, reg, MetricNameReady, map[string]string{})
}

// blockingFirstList makes the first List read the current state and then wait for release
// before returning, simulating a reconcile that read an older state and is delayed before
// publishing it.
type blockingFirstList struct {
	calls   atomic.Int32
	read    chan struct{}
	release chan struct{}
}

func newBlockingFirstList() *blockingFirstList {
	return &blockingFirstList{read: make(chan struct{}), release: make(chan struct{})}
}

func (b *blockingFirstList) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			err := c.List(ctx, list, opts...)
			if b.calls.Add(1) == 1 {
				close(b.read)
				<-b.release
			}
			return err
		},
	}
}

func TestHealthMetricsReconciler_OverlappingUpdatesPublishLatestState(t *testing.T) {
	ctx := context.Background()
	mgh := healthyMGH(testMGHNamespace, "mgh")
	mgh.Status.Phase = v1alpha4.GlobalHubProgressing
	blocker := newBlockingFirstList()
	c := fake.NewClientBuilder().WithScheme(newHealthTestScheme(t)).
		WithObjects(mgh).WithStatusSubresource(mgh).
		WithInterceptorFuncs(blocker.funcs()).Build()
	hm, reg := newActiveRecorder(t)
	r := NewHealthMetricsReconcilerWithRecorder(c, hm)

	var wg sync.WaitGroup
	wg.Add(2)
	// Reconcile A reads the Progressing state and is delayed before publishing it.
	go func() {
		defer wg.Done()
		_, err := r.Reconcile(ctx, healthMetricsRequest)
		assert.NoError(t, err)
	}()
	<-blocker.read

	// A newer status is committed and its reconcile B starts while A is outstanding.
	current := &v1alpha4.MulticlusterGlobalHub{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(mgh), current))
	current.Status.Phase = v1alpha4.GlobalHubRunning
	require.NoError(t, c.Status().Update(ctx, current))
	go func() {
		defer wg.Done()
		_, err := r.Reconcile(ctx, healthMetricsRequest)
		assert.NoError(t, err)
	}()

	// Give B time to run ahead of A if publication were not ordered.
	time.Sleep(100 * time.Millisecond)
	close(blocker.release)
	wg.Wait()

	v, ok := readyValue(t, reg)
	require.True(t, ok)
	assert.Equal(t, 1.0, v, "the newer Running status must win over the older outstanding publication")
	v, ok = gaugeValue(t, reg, MetricNamePhase, map[string]string{"phase": "Running"})
	require.True(t, ok)
	assert.Equal(t, 1.0, v)
	v, ok = gaugeValue(t, reg, MetricNamePhase, map[string]string{"phase": "Progressing"})
	require.True(t, ok)
	assert.Equal(t, 0.0, v)
}

func TestHealthMetricsReconciler_DeletionWithOlderPublicationOutstanding(t *testing.T) {
	ctx := context.Background()
	mgh := healthyMGH(testMGHNamespace, "mgh")
	blocker := newBlockingFirstList()
	c := fake.NewClientBuilder().WithScheme(newHealthTestScheme(t)).
		WithObjects(mgh).WithInterceptorFuncs(blocker.funcs()).Build()
	hm, reg := newActiveRecorder(t)
	r := NewHealthMetricsReconcilerWithRecorder(c, hm)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := r.Reconcile(ctx, healthMetricsRequest)
		assert.NoError(t, err)
	}()
	<-blocker.read

	// The MGH is deleted while the publication of its last state is outstanding.
	require.NoError(t, c.Delete(ctx, mgh))
	go func() {
		defer wg.Done()
		_, err := r.Reconcile(ctx, healthMetricsRequest)
		assert.NoError(t, err)
	}()

	time.Sleep(100 * time.Millisecond)
	close(blocker.release)
	wg.Wait()

	assert.Equal(t, 0, totalSeriesCount(t, reg), "a deleted MGH must not keep series from an older publication")
}

func TestHealthMetricsReconciler_PausedMGHCreatedAfterStartup(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(newHealthTestScheme(t)).Build()
	hm, reg := newActiveRecorder(t)
	r := NewHealthMetricsReconcilerWithRecorder(c, hm)

	// Startup with no MGH publishes nothing.
	_, err := r.Reconcile(ctx, healthMetricsRequest)
	require.NoError(t, err)
	assert.Equal(t, 0, totalSeriesCount(t, reg))

	// A paused MGH is created later; no operand reconcile ever writes its status.
	require.NoError(t, c.Create(ctx, pausedMGHWithoutStatus("mgh")))
	_, err = r.Reconcile(ctx, healthMetricsRequest)
	require.NoError(t, err)

	v, ok := readyValue(t, reg)
	require.True(t, ok, "a paused MGH must still publish ready")
	assert.Equal(t, 0.0, v)
	v, ok = gaugeValue(t, reg, MetricNamePhase, map[string]string{"phase": PhaseUnknown})
	require.True(t, ok, "a paused MGH without a phase must publish phase=Unknown")
	assert.Equal(t, 1.0, v)
}

func TestHealthMetricsReconciler_RecoversFromFailedInitialRead(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	c := fake.NewClientBuilder().WithScheme(newHealthTestScheme(t)).
		WithObjects(healthyMGH(testMGHNamespace, "mgh")).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if calls.Add(1) == 1 {
					return assert.AnError
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
	hm, reg := newActiveRecorder(t)
	r := NewHealthMetricsReconcilerWithRecorder(c, hm)

	_, err := r.Reconcile(ctx, healthMetricsRequest)
	require.Error(t, err, "a failed read must be returned so the workqueue retries it")
	assert.Equal(t, 0, totalSeriesCount(t, reg))

	_, err = r.Reconcile(ctx, healthMetricsRequest)
	require.NoError(t, err)
	v, ok := readyValue(t, reg)
	require.True(t, ok)
	assert.Equal(t, 1.0, v)
}

func TestHealthMetricsReconciler_MultipleMGHsPublishNothing(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(newHealthTestScheme(t)).
		WithObjects(healthyMGH(testMGHNamespace, "a"), healthyMGH("other", "b")).Build()
	hm, reg := newActiveRecorder(t)
	hm.SyncMGH(healthyMGH(testMGHNamespace, "a"))
	r := NewHealthMetricsReconcilerWithRecorder(c, hm)

	_, err := r.Reconcile(ctx, healthMetricsRequest)
	require.NoError(t, err)
	assert.Equal(t, 0, totalSeriesCount(t, reg))
}

// apiValidStatus fills the fields the MGH CRD schema requires.
func apiValidStatus(in v1alpha4.MulticlusterGlobalHubStatus) v1alpha4.MulticlusterGlobalHubStatus {
	out := *in.DeepCopy()
	now := metav1.Now()
	for i := range out.Conditions {
		out.Conditions[i].Reason = "Test"
		out.Conditions[i].LastTransitionTime = now
	}
	for k, comp := range out.Components {
		comp.Reason = "Test"
		comp.Message = "test"
		comp.LastTransitionTime = now
		out.Components[k] = comp
	}
	return out
}

// TestHealthMetricsController_ObservesMGHEvents runs the controller against a real API
// server: the initial list, add, update and delete events drive publication without any
// status writer, and stopping the controller clears every series.
func TestHealthMetricsController_ObservesMGHEvents(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; run via make unit-tests-operator")
	}
	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := testEnv.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = testEnv.Stop() })

	scheme := newHealthTestScheme(t)
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testMGHNamespace}}))

	// An MGH that exists before the controller starts is published from the initial list.
	existing := healthyMGH(testMGHNamespace, "existing")
	status := apiValidStatus(existing.Status)
	require.NoError(t, c.Create(ctx, existing))
	existing.Status = status
	require.NoError(t, c.Status().Update(ctx, existing))

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	require.NoError(t, err)
	reg := prometheus.NewRegistry()
	hm := NewHealthMetrics(reg)
	require.NoError(t, NewHealthMetricsReconcilerWithRecorder(mgr.GetClient(), hm).SetupWithManager(mgr))

	mgrCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(mgrCtx) }()
	t.Cleanup(cancel)

	eventually := func(cond func() bool, msg string) {
		t.Helper()
		require.Eventually(t, cond, 20*time.Second, 50*time.Millisecond, msg)
	}
	readyIs := func(want float64) func() bool {
		return func() bool {
			v, ok := readyValue(t, reg)
			return ok && v == want
		}
	}

	eventually(readyIs(1), "existing MGH must be published from the initial list")

	// Delete it: series are cleared once the MGH is gone.
	require.NoError(t, c.Delete(ctx, existing))
	eventually(func() bool { return totalSeriesCount(t, reg) == 0 }, "deleted MGH must clear all series")

	// A paused MGH created after startup is published without any status write.
	paused := pausedMGHWithoutStatus("paused")
	require.NoError(t, c.Create(ctx, paused))
	eventually(func() bool {
		v, ok := gaugeValue(t, reg, MetricNamePhase, map[string]string{"phase": PhaseUnknown})
		return ok && v == 1
	}, "paused MGH created after startup must publish phase=Unknown")
	eventually(readyIs(0), "paused MGH created after startup must publish ready=0")

	// A status update on the paused MGH is published as well.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(paused), paused))
	paused.Status = status
	require.NoError(t, c.Status().Update(ctx, paused))
	eventually(readyIs(1), "status update must be published")

	// Stopping the controller (leadership loss / shutdown) clears every series.
	cancel()
	require.NoError(t, <-done)
	assert.False(t, hm.IsActive())
	assert.Equal(t, 0, totalSeriesCount(t, reg))
}
