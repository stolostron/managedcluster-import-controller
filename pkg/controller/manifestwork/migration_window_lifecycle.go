// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package manifestwork

import (
	"context"
	"hash/fnv"
	"sync"
	"time"

	apiconstants "github.com/stolostron/cluster-lifecycle-api/constants"
	"github.com/stolostron/managedcluster-import-controller/pkg/helpers"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	workv1 "open-cluster-management.io/api/work/v1"
)

// Internal Global Hub-only work markers recording active and closed migration
// update windows. Not for general or disaster-recovery use.
const (
	migrationWindowActive             = "global-hub.open-cluster-management.io/migration-work-active"
	migrationWindowClosed             = "global-hub.open-cluster-management.io/migration-work-closed"
	eventReasonMigrationWindowExpired = "MigrationWindowExpired"

	maxRejectedWindowEntries = 1024
)

type rejectedWindowTracker struct {
	mu      sync.Mutex
	entries map[string]string
}

func (t *rejectedWindowTracker) record(cluster, key string) (duplicate bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = make(map[string]string)
	}
	if prev, ok := t.entries[cluster]; ok && prev == key {
		return true
	}
	if len(t.entries) >= maxRejectedWindowEntries {
		clear(t.entries)
	}
	t.entries[cluster] = key
	return false
}

func (t *rejectedWindowTracker) delete(cluster string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, cluster)
}

func (t *rejectedWindowTracker) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	clear(t.entries)
}

var rejectedMigrationWindows rejectedWindowTracker

// migrationWindowLocks serializes migration-window read/transition per cluster
// so concurrent reconciles (e.g. work-watch vs cluster-watch with
// MAX_CONCURRENT_RECONCILES > 1) cannot interleave closure and a stale reopen.
var migrationWindowLocks [64]sync.Mutex

func lockMigrationWindow(clusterName string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(clusterName))
	mu := &migrationWindowLocks[h.Sum32()%uint32(len(migrationWindowLocks))]
	mu.Lock()
	return mu.Unlock
}

// reconcileMigrationWindow uses fresh work state only while a Global Hub
// migration window opt-in, request, or active marker is present. Once closed
// and the cluster annotations are removed, later reconciles do not perform
// uncached GETs.
func (r *ReconcileManifestWork) reconcileMigrationWindow(
	ctx context.Context, cluster *clusterv1.ManagedCluster, cached *workv1.ManifestWork,
) (handled bool, requeueAfter time.Duration, err error) {
	// Never touch cluster-scoped dedupe state when iterating sibling works
	// such as <cluster>-klusterlet-crds.
	if cached.Name != cluster.Name+"-klusterlet" {
		return false, 0, nil
	}
	if cluster.Annotations[migrationWindowOptIn] == "" && cluster.Annotations[migrationWindowRequest] == "" &&
		cached.Annotations[migrationWindowActive] == "" {
		rejectedMigrationWindows.delete(cluster.Name)
		return false, 0, nil
	}

	unlock := lockMigrationWindow(cluster.Name)
	defer unlock()

	// Re-read the ManagedCluster inside the per-cluster critical section so a
	// concurrent reconcile that paused before the lock cannot reopen a window
	// using stale opt-in/request annotations after another reconcile closed it.
	if r.clientHolder.RuntimeClient != nil {
		freshCluster := &clusterv1.ManagedCluster{}
		if err := r.clientHolder.RuntimeClient.Get(ctx, types.NamespacedName{Name: cluster.Name}, freshCluster); err != nil {
			if apierrors.IsNotFound(err) {
				rejectedMigrationWindows.delete(cluster.Name)
				return true, 0, nil
			}
			return true, 0, err
		}
		if !freshCluster.DeletionTimestamp.IsZero() {
			return true, 0, nil
		}
		if _, disabled := freshCluster.Annotations[apiconstants.DisableAutoImportAnnotation]; !disabled {
			return false, 0, nil
		}
		cluster = freshCluster
	}

	work, err := r.clientHolder.WorkClient.WorkV1().ManifestWorks(cached.Namespace).Get(ctx, cached.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return true, 0, nil
		}
		return true, 0, err
	}
	now := time.Now()
	locked, lockErr := buildMigrationLockedConfigs(work.Spec.Workload.Manifests, work.Spec.ManifestConfigs)
	var eval migrationWindowEvaluation
	if lockErr != nil {
		// Fail closed: malformed manifests must never open a window; keep all
		// decodable manifests ReadOnly, preserve existing configs, and report the rejection.
		eval = migrationWindowEvaluation{
			desired:      locked,
			rejectReason: "malformed workload manifest: " + lockErr.Error(),
		}
	} else {
		eval = evaluateMigrationWindow(cluster, work, locked, now)
	}

	active := lockErr == nil && eval.active && !helpers.ManifestConfigsEqual(locked, eval.desired)
	if active {
		requeueAfter = time.Until(eval.expiresAt)
		if requeueAfter < time.Second {
			requeueAfter = time.Second
		}
		rejectedMigrationWindows.delete(cluster.Name)
	}

	updated := work.DeepCopy()
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	eventType := corev1.EventTypeNormal
	reason := ""
	message := "Migration update window changed for work %s"
	if active {
		request := cluster.Annotations[migrationWindowRequest]
		if updated.Annotations[migrationWindowActive] != request {
			updated.Annotations[migrationWindowActive] = request
			delete(updated.Annotations, migrationWindowClosed)
			reason = "MigrationWindowOpened"
			message = "Migration update window opened for work %s"
		}
	} else if request := updated.Annotations[migrationWindowActive]; request != "" {
		delete(updated.Annotations, migrationWindowActive)
		updated.Annotations[migrationWindowClosed] = request
		if eval.expired {
			eventType = corev1.EventTypeWarning
			reason = eventReasonMigrationWindowExpired
			message = "Migration update window expired and ReadOnly restored for work %s"
		} else {
			reason = "MigrationWindowClosed"
			message = "Migration update window closed and ReadOnly restored for work %s"
		}
	}

	// Emit MigrationWindowRejected at most once per distinct rejected request,
	// and never for a request already recorded as closed.
	emitRejected := func() {
		if active || eval.rejectReason == "" || reason == eventReasonMigrationWindowExpired {
			return
		}
		rawReq := cluster.Annotations[migrationWindowRequest]
		if rawReq != "" && updated.Annotations[migrationWindowClosed] == rawReq {
			return
		}
		rejectKey := cluster.Annotations[migrationWindowOptIn] + "|" + rawReq + "|" + eval.rejectReason
		if rejectedMigrationWindows.record(cluster.Name, rejectKey) {
			return
		}
		r.mcRecorder.Eventf(cluster, nil, corev1.EventTypeWarning, "MigrationWindowRejected",
			"ReconcileMigrationWindow", "Migration update window rejected for work %s: %s", work.Name, eval.rejectReason)
	}

	// Recheck the deadline right before committing an opening write so a slow
	// reconcile does not persist an active window after expiresAt has passed.
	if active && !time.Now().Before(eval.expiresAt) {
		active = false
		eval.expired = true
		eval.desired = locked
		requeueAfter = 0
		if request := work.Annotations[migrationWindowActive]; request != "" {
			delete(updated.Annotations, migrationWindowActive)
			updated.Annotations[migrationWindowClosed] = request
			eventType = corev1.EventTypeWarning
			reason = eventReasonMigrationWindowExpired
			message = "Migration update window expired and ReadOnly restored for work %s"
		} else {
			delete(updated.Annotations, migrationWindowActive)
			reason = ""
			eval.rejectReason = "migration window request expired"
		}
	}

	if reason == "" && helpers.ManifestConfigsEqual(work.Spec.ManifestConfigs, eval.desired) {
		emitRejected()
		return true, requeueAfter, nil
	}
	updated.Spec.ManifestConfigs = eval.desired
	if _, err := r.clientHolder.WorkClient.WorkV1().ManifestWorks(updated.Namespace).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
		return true, requeueAfter, err
	}
	if reason != "" {
		r.mcRecorder.Eventf(cluster, nil, eventType, reason, "ReconcileMigrationWindow", message, work.Name)
	}
	emitRejected()
	return true, requeueAfter, nil
}
