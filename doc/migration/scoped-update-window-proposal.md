# ACM-47689: scoped source-work update protocol

Paired with `stolostron/managedcluster-import-controller#1465` to replace `#2921` and `stolostron/managedcluster-import-controller#1339`.

## Implemented sequence

1. **Preflight (`validateMigrationSourceWorks`):** on ACM 2.17+ and ACM 5+, verify every selected cluster's `<cluster>-klusterlet` ManifestWork exists, has a UID, is not deleting, decodes cleanly, and has no conflicting migration baseline before creating any Secret, KlusterletConfig, or annotation. ACM 2.14–2.16 stay on the legacy `KlusterletConfig` annotation path.
2. **Prepare while ReadOnly (`prepareMigrationSourceWork`):** record the original registration baseline in `global-hub.open-cluster-management.io/migration-work-baseline` and write the target bootstrap Secret + `Klusterlet` (`MultipleHubs=Enable`, `LocalSecrets`) into `work.Spec.Workload.Manifests` while the work is still `ReadOnly`.
3. **Request scoped window & require capability acknowledgement (`requestMigrationWindow` + `waitForMigrationWindowActive`):** set the internal Global Hub-only flags `global-hub.open-cluster-management.io/allow-manifestwork-update="true"` and the JSON `global-hub.open-cluster-management.io/migration-work-request` bound to `migrationID`, `workUID`, `payloadSHA256`, `bootstrapSecret`, and `expiresAt` (clamped to the controller's `30m` maximum window duration). Wait until the installed import controller writes the matching `global-hub.open-cluster-management.io/migration-work-active` acknowledgement and unlocks the target Secret and Klusterlet (while leaving the operator Deployment and CRD work `ReadOnly`). An ACM version string alone is not treated as proof of controller support.
4. **Applied gate with batch-scaled reserve (`waitForMigrationSourceWorksApplied` + `recordMigrationSourceWorksApplied`):** reserve `20s + 2s/cluster` (capped at `90s`) for cutover, wait for `Applied=True` at the current generation, and persist `global-hub.open-cluster-management.io/migration-work-applied` so retries after partial lock are idempotent.
5. **Close window before cutover (`closeMigrationWindows`):** remove `allow-manifestwork-update` while retaining `migration-work-request`, wait until `migration-work-active` clears, `migration-work-closed` matches the request, and all `ManifestConfigs` are `ReadOnly`, then delete `migration-work-request` and set `HubAcceptsClient=false`.
6. **Rollback (`restoreMigrationSourceWork`):** close any active migration window and confirm `ReadOnly` before mutating the work, restore the recorded baseline on the source `ManifestWork`, and clear `allow-manifestwork-update`, `migration-work-request`, and baseline/applied markers before `rollbackInitializing` drops `disable-auto-import` (at which point the import controller lifts `ReadOnly` and the work-agent applies the restored source configuration).

## Upgrade order

Wait for stolostron/managedcluster-import-controller#1465 to merge. Deploy the controller build that contains it on each scoped-mode source hub before deploying this agent. An ACM version alone is not a capability acknowledgement. Do not bypass the acknowledgement on timeout.

Complete or roll back in-flight migrations before upgrading the agent. Older agents did not persist a migration-bound initialization mode. If that record is absent, registration stops rather than inferring legacy mode from the current ACM version and bypassing a scoped cutover gate.

## Remaining gates before merge

- [ ] Maintainer agreement on the wire contract and constant ownership.
- [ ] Live Hive-spoke migration, delayed reconciliation, restart, rollback, and DR restore validation with exact paired builds.
