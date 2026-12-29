# ACM-47689: scoped source-work update protocol

Paired with `stolostron/managedcluster-import-controller#1465` to replace `#2921` and `stolostron/managedcluster-import-controller#1339`.

## Implemented sequence

1. **Version check:** read `status.currentVersion` from the `MultiClusterHub`. If an MCH exists but its version is empty or cannot be parsed, Initializing fails and retries. The agent does not guess the legacy path, because on ACM 2.17+ and ACM 5+ that guess only fails later as a Registering timeout.
2. **Preflight (`validateMigrationSourceWorks`):** on ACM 2.17+ and ACM 5+, verify every selected cluster's `<cluster>-klusterlet` ManifestWork exists, has a UID, is not deleting, decodes cleanly, and has no conflicting migration baseline before creating any Secret, KlusterletConfig, or annotation. A target hub whose bootstrap Secret name equals `bootstrap-hub-kubeconfig` or `bootstrap-hub-kubeconfig-current-hub` is rejected. ACM 2.14–2.16 stay on the legacy `KlusterletConfig` annotation path.
3. **Wait for ReadOnly (`waitForSourceWorkLocked`):** after `disable-auto-import` is set, wait until the import controller has stamped the Klusterlet manifest `ReadOnly` before staging anything.
4. **Prepare while ReadOnly (`prepareMigrationSourceWork`):** record the original registration baseline in `global-hub.open-cluster-management.io/migration-work-baseline` and write the target bootstrap Secret (with an explicit `ReadOnly` strategy), the current-hub Secret, and the `Klusterlet` (`MultipleHubs=Enable`, `LocalSecrets`) into `work.Spec.Workload.Manifests`. A pre-existing current-hub Secret is recorded verbatim in the baseline.
5. **Request scoped window & require capability acknowledgement (`requestMigrationWindow` + `waitForMigrationWindowActive`):** set the internal Global Hub-only flags `global-hub.open-cluster-management.io/allow-manifestwork-update="true"` and the JSON `global-hub.open-cluster-management.io/migration-work-request` bound to `migrationID`, `workUID`, `payloadSHA256`, `bootstrapSecret`, and `expiresAt`. A request that belongs to another migration is never replaced. Wait until the installed import controller writes the matching `global-hub.open-cluster-management.io/migration-work-active` acknowledgement and unlocks the target Secret and Klusterlet (while leaving the operator Deployment and CRD work `ReadOnly`). The batch shares one acknowledgement budget of `60s + 2s/cluster` (capped at `3m`). An ACM version string alone is not treated as proof of controller support.
6. **Renew the window (`renewMigrationWindows`):** `expiresAt` is `min(stage deadline, now + 30m)`. The window opens in Initializing, but the Applied gate runs in Registering, after Deploying. At the start of Registering the agent re-issues each request with the Registering deadline (same work UID and payload digest) and waits for the new acknowledgement. During the Applied wait, a request that is less than two minutes from expiry is renewed again.
7. **Applied gate with batch-scaled reserve (`waitForMigrationSourceWorksApplied` + `recordMigrationSourceWorksApplied`):** reserve `20s + 2s/cluster` (capped at `90s`) for cutover, poll once per second for `Applied=True` at the current generation, and persist `global-hub.open-cluster-management.io/migration-work-applied` so retries after partial lock are idempotent. Each cluster keeps its last error until it passes, and every change of that error is logged.
8. **Close window before cutover (`closeMigrationWindows`):** remove `allow-manifestwork-update` while retaining `migration-work-request`, wait until `migration-work-active` clears, `migration-work-closed` matches the request, and all `ManifestConfigs` are `ReadOnly`, then delete `migration-work-request` and set `HubAcceptsClient=false`.
9. **Cleaning (`clearMigrationSourceMarkers`):** after a confirmed cutover, remove this migration's baseline and applied records from the source work and its `source-migration-mode` record from the source ManagedCluster, then delete the source cluster as before. A cluster that stays on the source hub can therefore be migrated again. A baseline left by a different migration that recorded its Applied generation is treated as stale and replaced; a foreign baseline without that record still blocks preflight, because it may be the only copy of the original configuration.
10. **Rollback (`restoreMigrationSourceWork`):** close any active migration window and confirm `ReadOnly` before mutating the work, restore the recorded baseline on the source `ManifestWork` (including a pre-existing current-hub Secret), and clear `allow-manifestwork-update`, `migration-work-request`, and baseline/applied markers before `rollbackInitializing` drops `disable-auto-import` (at which point the import controller lifts `ReadOnly` and the work-agent applies the restored source configuration).

## Wire contract ownership

The annotation names, the request JSON fields and the `30m` maximum are duplicated in the import controller (`pkg/controller/manifestwork/migration_window.go` and `migration_window_lifecycle.go`). Change both repositories together. `TestMigrationWindowWireContractIsPinned` fails on a one-sided change.

## Agent ManifestWork write scope

The agent ClusterRole grants `update` on `manifestworks` cluster-wide, because the names of the works to change depend on the clusters selected at runtime. A `ValidatingAdmissionPolicy` (`multicluster-global-hub-agent-klusterlet-work-only`) and its binding limit that grant: an UPDATE of a ManifestWork by the agent ServiceAccount is denied unless the work is named `<namespace>-klusterlet`. The policy is rendered only where the API server serves `admissionregistration.k8s.io/v1` `ValidatingAdmissionPolicy` (Kubernetes 1.30 and later).

## Upgrade order

Wait for stolostron/managedcluster-import-controller#1465 to merge. Deploy the controller build that contains it on each scoped-mode source hub before deploying this agent. An ACM version alone is not a capability acknowledgement. Do not bypass the acknowledgement on timeout.

Complete or roll back in-flight migrations before upgrading the agent. Older agents did not persist a migration-bound initialization mode. If that record is absent, registration stops rather than inferring legacy mode from the current ACM version and bypassing a scoped cutover gate.

## Recovery: agent removed during a migration

The agent removes its own annotations on success and on rollback. If the agent is uninstalled, its pod is lost for good, or the Migration CR is abandoned in the middle of a migration, nothing removes them. The cluster stays safe: the import controller closes the window at `expiresAt` and restores `ReadOnly`. But the import controller keeps taking its migration path for the cluster, and the next migration of that cluster fails its ownership checks.

On the source hub, for each affected cluster:

1. Remove the window annotations from the ManagedCluster:

   ```sh
   oc annotate managedcluster <cluster> global-hub.open-cluster-management.io/allow-manifestwork-update- global-hub.open-cluster-management.io/migration-work-request- global-hub.open-cluster-management.io/source-migration-mode-
   ```

2. Wait until the `<cluster>-klusterlet` ManifestWork in namespace `<cluster>` has no `global-hub.open-cluster-management.io/migration-work-active` annotation.
3. If the migration did not cut over (the cluster is still connected to the source hub), remove the `import.open-cluster-management.io/disable-auto-import` annotation from the ManagedCluster. The import controller then renders the klusterlet work again from the import Secret, and the work agent applies the original source configuration.
4. Remove the bookkeeping annotations from the work:

   ```sh
   oc annotate manifestwork -n <cluster> <cluster>-klusterlet global-hub.open-cluster-management.io/migration-work-baseline- global-hub.open-cluster-management.io/migration-work-applied- global-hub.open-cluster-management.io/migration-applied-request-
   ```

## Known limitation: current-hub Secret

The import controller window unlocks only the target bootstrap Secret and the Klusterlet. The current-hub Secret (`bootstrap-hub-kubeconfig-current-hub`) is added without a strategy, so the work agent creates it before the import controller stamps it `ReadOnly`. If the controller locks it first, the Secret is never created and the Applied gate fails, which leads to rollback instead of a cutover without a fallback hub. A follow-up in the import controller should unlock this Secret with the target Secret.

## Remaining gates before merge

- [ ] Maintainer agreement on the wire contract and constant ownership.
- [ ] Live Hive-spoke migration, delayed reconciliation, restart, rollback, and DR restore validation with exact paired builds.
