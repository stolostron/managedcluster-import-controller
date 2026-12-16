// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package manifestwork

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	workv1 "open-cluster-management.io/api/work/v1"
)

func TestOptionalMigrationWindowEvents(t *testing.T) {
	oldCluster := &clusterv1.ManagedCluster{}
	newCluster := oldCluster.DeepCopy()
	newCluster.Annotations = map[string]string{"unrelated": "value"}
	if migrationWindowClusterChanged(oldCluster, newCluster) {
		t.Fatal("unrelated annotation broadened cluster predicate")
	}
	newCluster.Annotations[migrationWindowOptIn] = "true"
	if !migrationWindowClusterChanged(oldCluster, newCluster) {
		t.Fatal("opening request was not enqueued")
	}
	if !migrationWindowClusterChanged(newCluster, oldCluster) {
		t.Fatal("removing request was not enqueued")
	}
	if migrationWindowClusterChanged(newCluster, newCluster) {
		t.Fatal("identical cluster was enqueued")
	}
	oldWork := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{Name: "test-klusterlet"}}
	newWork := oldWork.DeepCopy()
	newWork.Spec.ManifestConfigs = []workv1.ManifestConfigOption{{UpdateStrategy: &workv1.UpdateStrategy{Type: workv1.UpdateStrategyTypeReadOnly}}}
	if migrationWindowWorkChanged(oldWork, newWork) {
		t.Fatal("ordinary config update broadened work predicate")
	}
	oldWork.Annotations = map[string]string{migrationWindowActive: "request"}
	if !migrationWindowWorkChanged(oldWork, newWork) {
		t.Fatal("stale-cache closure event was dropped")
	}
	if migrationWindowWorkChanged(oldWork, oldWork) {
		t.Fatal("identical work was enqueued")
	}
	newWork = oldWork.DeepCopy()
	delete(newWork.Annotations, migrationWindowActive)
	newWork.Annotations[migrationWindowClosed] = "request"
	if !migrationWindowWorkChanged(oldWork, newWork) {
		t.Fatal("closure acknowledgement was dropped")
	}
}
