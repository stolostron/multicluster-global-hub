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
	"fmt"
	"sync"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
	"github.com/stolostron/multicluster-global-hub/pkg/logger"
)

var log = logger.DefaultZapLogger()

const healthMetricsControllerName = "mgh-health-metrics"

// healthMetricsRequest is the single work item of the health metrics controller. Every
// MulticlusterGlobalHub event maps to it, so the workqueue collapses bursts of events
// into one reconcile and never processes two reconciles at the same time.
var healthMetricsRequest = reconcile.Request{NamespacedName: types.NamespacedName{
	Name: healthMetricsControllerName,
}}

// HealthMetricsReconciler is the only publisher of the MulticlusterGlobalHub health gauges.
//
// It observes MGH state directly instead of relying on status writers: every add, update
// and delete of an MGH (including the initial list when the informer starts) enqueues the
// same request, and each reconcile reads the current MGH from the reader and publishes it.
// Publication is therefore independent of pausing and of operand reconciliation, a
// reconcile can never publish a state older than one already published, and a failed read
// is retried with backoff by the workqueue.
//
// The controller runs only on the elected leader. The recorder is activated when the
// controller starts and deactivated (clearing every series) when it stops.
type HealthMetricsReconciler struct {
	reader   client.Reader
	recorder *HealthMetrics

	// mu serializes read+publish so that a reconcile that read an older MGH state cannot
	// publish after one that read a newer state, even when Reconcile is called concurrently.
	mu sync.Mutex
}

// NewHealthMetricsReconciler creates the health metrics controller wired to DefaultHealthMetrics.
func NewHealthMetricsReconciler(reader client.Reader) *HealthMetricsReconciler {
	return NewHealthMetricsReconcilerWithRecorder(reader, DefaultHealthMetrics)
}

// NewHealthMetricsReconcilerWithRecorder creates the health metrics controller wired to recorder.
func NewHealthMetricsReconcilerWithRecorder(reader client.Reader, recorder *HealthMetrics) *HealthMetricsReconciler {
	return &HealthMetricsReconciler{reader: reader, recorder: recorder}
}

// Reconcile publishes the current MGH status. The request key is ignored.
func (r *HealthMetricsReconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	mghList := &v1alpha4.MulticlusterGlobalHubList{}
	if err := r.reader.List(ctx, mghList); err != nil {
		// Keep the last published series and retry with backoff.
		return reconcile.Result{}, fmt.Errorf("failed to list MulticlusterGlobalHub for health metrics: %w", err)
	}

	switch len(mghList.Items) {
	case 0:
		r.recorder.Reset()
	case 1:
		r.recorder.SyncMGH(&mghList.Items[0])
	default:
		// The operator ignores the MGH unless exactly one exists (config.GetMulticlusterGlobalHub).
		log.Warnf("found %d MulticlusterGlobalHub instances; health metrics are only published for a single instance",
			len(mghList.Items))
		r.recorder.Reset()
	}
	return reconcile.Result{}, nil
}

// start activates the recorder for the lifetime of ctx and enqueues the initial reconcile,
// so that "no MGH" is also published and a failed first read is retried. It is used as a
// raw source of the controller: sources start before any worker runs and only on the leader.
func (r *HealthMetricsReconciler) start(ctx context.Context,
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) error {
	r.recorder.SetActive(true)
	go func() {
		<-ctx.Done()
		r.recorder.SetActive(false)
	}()
	q.Add(healthMetricsRequest)
	return nil
}

// SetupWithManager registers the controller. Like other controllers it runs only on the leader.
func (r *HealthMetricsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named(healthMetricsControllerName).
		WatchesRawSource(source.Func(r.start)).
		Watches(&v1alpha4.MulticlusterGlobalHub{}, handler.EnqueueRequestsFromMapFunc(
			func(context.Context, client.Object) []reconcile.Request {
				return []reconcile.Request{healthMetricsRequest}
			})).
		Complete(r)
}
