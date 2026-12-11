// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package manifestwork

import (
	"github.com/stolostron/managedcluster-import-controller/pkg/helpers"
	workv1 "open-cluster-management.io/api/work/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// These additional predicates are inert for objects outside the proposed protocol.
// They do not replace the controller's existing name or workload filters.
func migrationWindowClusterChanged(old, current client.Object) bool {
	if old == nil || current == nil {
		return false
	}
	for _, key := range []string{migrationWindowOptIn, migrationWindowRequest} {
		if old.GetAnnotations()[key] != current.GetAnnotations()[key] {
			return true
		}
	}
	return false
}

func migrationWindowWorkChanged(oldObject, newObject client.Object) bool {
	old, oldOK := oldObject.(*workv1.ManifestWork)
	current, newOK := newObject.(*workv1.ManifestWork)
	if !oldOK || !newOK || old == nil || current == nil {
		return false
	}
	participating := false
	for _, key := range []string{migrationWindowActive, migrationWindowClosed} {
		oldValue, currentValue := old.Annotations[key], current.Annotations[key]
		if oldValue != currentValue {
			return true
		}
		participating = participating || oldValue != "" || currentValue != ""
	}
	return participating && !helpers.ManifestConfigsEqual(old.Spec.ManifestConfigs, current.Spec.ManifestConfigs)
}
