# Multicluster Golbal Hub Development

## Go version

1.17

## Conventions

### Versioning

We use [the go modules semantic versioning convention](https://blog.golang.org/publishing-go-modules#TOC_3.), the git tags of the form `vMAJOR.MINOR.PATCH`. The major version for this POC is `0`. The depending modules should specify the versions of the hub-of-hubs repositories explicitly, and not use pseudo-verisons (like `v0.0.0-20200610161514-939cead3902c`).

The hub-of-hubs modules should use common versions of the dependencies. See [the list of the dependencies, and the versions to use in the POC](versions.md).

### Context usage

`Context.Background()` should be defined in the beginning of each "main" method, such as `Reconcile`, or of a method to be called as a go routine,  and then passed to all the called methods. The functions that handle timers/timeouts/cancel events must handle cancelling the context.

References:
* http://p.agnihotry.com/post/understanding_the_context_package_in_golang/
* https://blog.golang.org/context

### Errors vs logging

All the errors should be wrapped before returning, using `fmt.Errorf("Some description: %w", err)`. The errors should only be logged once in the "main" method, such as `Reconcile` or methods that do not return errors.

References:
* https://www.orsolabs.com/post/go-errors-and-logs/

### Logging

We use controller-runtime logging and its [Logging guidelines](https://github.com/kubernetes-sigs/controller-runtime/blob/master/TMP-LOGGING.md).

### Concurrency

We should use go routines where possible. Note that the database concurrency is limited by the maximal number of database connections (about 100). The multiple connections to a database are handled by pgx connection pool.

### Using controller-runtime Manager

While using [controller-runtime Manager](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/manager) for controllers seems to be an obvious choice,
using [controller-runtime's Manager](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/manager) for other components (for example for DB synchronizers)
is not. We try to use [controller-runtime's Manager](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/manager) as much as possible, even for running components that are not controllers.

[controller-runtime's Manager](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/manager) provides the following functionality in addition to managing controllers:

   * Kubernetes client with caching
   * start/stop [Runnables](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/manager#Runnable).
   * signal handling
   * leader election
   * metrics
   * health/ready checks
   * client-side event processing

See [an example of using controller-runtime Manager features](https://github.com/kubernetes-sigs/kubebuilder/blob/master/docs/book/src/cronjob-tutorial/testdata/project/main.go).

### Running as singletons

All the components are designed to run as singletons (a single active replica), since there is no load balancing between components. We use leader election of [controller-runtime's Manager](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/manager) to implement the singleton pattern.

### Events

Currently we do not produce events.

### Metrics

The operator serves metrics over HTTPS on `:8443/metrics`. Callers need a bearer token that is allowed to `get` the non-resource URL `/metrics`. Besides the controller-runtime metrics, the leader publishes the health of the `MulticlusterGlobalHub` (MGH), as long as there is exactly one instance:

| Gauge | Description |
| --- | --- |
| `multicluster_global_hub_ready` | 1 if the phase is `Running` and the `Ready` condition is `True`, otherwise 0. |
| `multicluster_global_hub_phase{phase}` | 1 for the current phase, 0 for the others. An unrecognized phase is reported as `Unknown`. |
| `multicluster_global_hub_status_condition{condition,status}` | 1 for the current status (`true`, `false` or `unknown`) of the condition, 0 for the others. |
| `multicluster_global_hub_component_status_condition{component,condition,status}` | The same for the condition of each component. |

They describe the MGH in the operator namespace; instances in other namespaces are ignored.

Only these conditions and components are exposed, and only if they are present in the MGH status. Adding one adds metric series, so review the cardinality and update the tests and this list first:

- Conditions: `Ready`, `Database`, `ACMResourceReady`, `BackupLabelAdded`.
- Components, only with the condition `Available`: `kafka`, `multicluster-global-hub-postgresql`, `multicluster-global-hub-manager`, `multicluster-global-hub-grafana`, `inventory-api`.

On OpenShift, the platform Prometheus scrapes the endpoint, whether or not an MGH exists (if the `ServiceMonitor` CRD is missing, the operator keeps checking for it):

- The operator creates a `ServiceMonitor` for its metrics Service and labels its namespace with `openshift.io/cluster-monitoring=true`. It repairs both when they are changed or removed. The Service owns the `ServiceMonitor`, so uninstalling the operator removes it.
- The operator doesn't grant Prometheus any permissions. It relies on the platform's own RBAC to discover the Service, its endpoints and pods, and to `get` `/metrics`.

When the operator runs locally (`make -C operator run`), there is no mounted serving certificate and the endpoint uses a self-signed one.

### Health/ready checks

Currently we do not use health/ready checks.

### Constants

Global constants that can be used by global hub operator, manager and agent should be defined in [pkg/constants/constants.go](pkg/constants/constants.go). Operator constants that can only be used by operator should be defined in [operator/pkg/constants/constants.go](operator/pkg/constants/constants.go).

When a new constant is defined, constant should be reflect the usage of the constant, for example, `GlobalHubOwnerLabelKey` is the constant of label key added to resources managed by global hub.

Also make sure the new constant goes to correct section, if no section is suitable for the new constant, create new section and add comments for the section and new constant usage.

## Build

* [Makefile](https://github.com/stolostron/multicluster-global-hub/blob/main/Makefile)
* [Dockerfile](https://github.com/stolostron/multicluster-global-hub/blob/main/manager/Dockerfile)

## Formatting

* [GCI](https://github.com/daixiang0/gci) for ordering imports.
* [gofumpt](https://github.com/mvdan/gofumpt) for formatting (a stricter tool than `go fmt`).
* `go fmt`

## Linting

* `go vet`
* [golangci-lint](https://github.com/golangci/golangci-lint), minimal version 1.43.0, the settings file is [.golangci.yaml](https://github.com/stolostron/hub-of-hubs-spec-sync/blob/main/.golangci.yaml).

❗Remember to copy [.golangci.yaml](https://github.com/stolostron/hub-of-hubs-spec-sync/blob/main/.golangci.yaml) into your repo directory before linting.

ℹ️ If you want to specify something as false-positive, use the [//nolint](https://golangci-lint.run/usage/false-positives/) comment.

ℹ️ If you see stale errors from [golangci-lint](https://github.com/golangci/golangci-lint), run `golangci-lint cache clean`.

## Tests

We did not implement any unit/e2e tests for this POC.
