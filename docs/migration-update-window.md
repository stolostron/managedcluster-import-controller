# Proposed migration update window (ACM-47689)

Status: draft protocol for paired import-controller and Global Hub PRs. This is not a supported interface until reviewed and validated. Existing PRs #1339 and stolostron/multicluster-global-hub#2921 remain unchanged.

## Boundary

Normal import, hosted mode, work creation, and disaster recovery retain existing behavior. The optional path operates only while disable-auto-import is present, on an existing `<cluster>-klusterlet` ManifestWork. The CRD work and operator deployment remain protected. Existing ManifestWork predicates are not replaced or broadened globally.

Global Hub **must** prepare and write the target payload into `<cluster>-klusterlet` while the work is still `ReadOnly`, and only then set the internal Global Hub-only flags `global-hub.open-cluster-management.io/allow-manifestwork-update` to exactly `true` and add the JSON `global-hub.open-cluster-management.io/migration-work-request` annotation on the ManagedCluster. These annotations are strictly reserved for Multicluster Global Hub managed cluster migration and must not be used by any other controller, DR workflow, or external caller. Modifying the workload while a window is open causes the controller to detect the digest mismatch on reconcile, close the window, and restore `ReadOnly` (note: because the workload write and the controller's relock write are separate Kubernetes updates rather than atomic admission checks, a replacement payload written while a window is already open may be observed by the work agent before the controller relocks; callers must close the window and confirm `ReadOnly` before writing a different payload).

```json
{"version":"v1","migrationID":"migration-uid","workUID":"existing-work-uid","payloadSHA256":"sha256-of-workload-json","bootstrapSecret":"bootstrap-target-hub","expiresAt":"2026-12-09T02:00:00Z"}
```

The digest covers `json.Marshal(work.Spec.Workload)`; it excludes ManifestConfigs and metadata, which change as the window opens or closes. Both implementations must use matching serialization and contract fixtures. The request does not contain credentials.

**Authorization boundary:** `migrationID` is a correlation/audit identifier, not a cryptographic credential. The authorization boundary is Kubernetes RBAC permission to edit `ManagedCluster` annotations: any principal permitted to update `ManagedCluster` annotations can request a temporary window for the target bootstrap Secret and `Klusterlet`.

## Preconditions

- The source work exists, has the requested UID and payload digest, and is not deleting.
- The request has a supported version, migration identity, nonempty target secret name, and an unexpired deadline bounded by the wire-contract maximum duration (`30m` from the controller's current time). Clients (including Global Hub) must cap `expiresAt` to `min(stageDeadline, now + 30m)` and renew if a stage runs longer; far-future or expired deadlines are rejected without unlocking resources.
- The payload contains that bootstrap Secret in `open-cluster-management-agent` and a Klusterlet with MultipleHubs enabled and a LocalSecrets reference to that secret.
- All resource identifiers are unambiguous. Invalid or malformed manifests fail closed (the controller refuses to open the window); unknown kinds outside `genericScheme` (such as `config.openshift.io/v1 Proxy`) are decoded via `unstructured` and kept `ReadOnly` on the migration path without panicking (the existing default `buildManifestConfigs` path is left untouched).
- Only the target bootstrap Secret and the Klusterlet are writable. All other workload manifests retain `ReadOnly` configurations. Window construction preserves unrelated `ManifestConfigs` (such as `FeedbackRules` and non-workload entries) across open and close; `ReadOnly` closure guarantees apply to all workload-matching manifests, so clients verifying closure should check `ReadOnly` on workload manifests rather than requiring non-workload config entries to carry `UpdateStrategy: ReadOnly`.

## Acknowledgement and closure

The controller persists a request-bound active marker and the information necessary to restore protection on the source work. This is acknowledgement that the installed controller implements the proposed contract; an ACM version number alone is not evidence of support.

Global Hub waits for that acknowledgement and `Applied=True` at the current generation with the same UID and payload digest. It then removes the opt-in but retains the request until closure is acknowledged. This keeps the closure path identifiable even when the work informer has not observed the opening update. Before cutover, it verifies the controller has restored ReadOnly protection and recorded closure of the matching request; only then does it remove the request. The source admission flag remains enabled if any selected cluster fails a gate.

The optional controller path must converge after request removal, expiry, cache delay and restart. A persisted active marker keeps closure distinguishable from ordinary DR handling after the ManagedCluster annotation disappears. Timer-based reconciliation is bounded to active windows. No new CRD or controller is proposed.

The controller emits events when the window opens, closes, expires, or is rejected. A copied request cannot unlock a recreated work because its UID differs. This protects that specific restore scenario, not every possible backup/restore ordering.

## Rollback

Global Hub first closes the target update window and confirms protection. It restores the recorded source payload and uses a separately bound rollback apply request before resuming normal source operation. Removing annotations or rewriting the API object alone does not prove the spoke restored its source configuration. Rollback behavior must be validated on a real spoke before merge.

## Review and validation gates

1. Maintainer agreement on the annotation contract, active/closed markers, deadline rules, targeted resource configuration and compatibility rollout.
2. Tests: default path unchanged; both annotations with no works; second reconcile after work creation; wrong UID/digest; malformed/false opt-in; CRD/deployment protection; payload replacement; stale cache; closure; expiry; restart; unknown kinds; partial batch; rollback.
3. Exact paired-build Hive tests: migration, delayed reconciliation, interrupted migration, restart and rollback, plus DR restore with copied annotations.

The shared constant location remains a review question. Do not add a third repository/dependency bump silently; keep the proposed wire schema documented and test matching fixtures across the two drafts.
