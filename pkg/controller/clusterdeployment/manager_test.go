// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package clusterdeployment

import (
	"testing"

	"github.com/stolostron/managedcluster-import-controller/pkg/controller/clusterdeployment/capoa"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestManagedClusterUpdateEnqueuesCAPOABindingChanges(t *testing.T) {
	cases := []struct {
		name     string
		old      map[string]string
		new      map[string]string
		expected bool
	}{
		{
			name:     "ignores an unrelated update",
			old:      map[string]string{"unrelated": "unchanged"},
			new:      map[string]string{"unrelated": "unchanged"},
			expected: false,
		},
		{
			name:     "enqueues a binding addition",
			new:      map[string]string{capoa.ClusterDeploymentAnnotation: "tenant-namespace/control-plane"},
			expected: true,
		},
		{
			name:     "enqueues a binding correction",
			old:      map[string]string{capoa.ClusterDeploymentAnnotation: "old-namespace/old-control-plane"},
			new:      map[string]string{capoa.ClusterDeploymentAnnotation: "tenant-namespace/control-plane"},
			expected: true,
		},
		{
			name:     "enqueues a binding removal",
			old:      map[string]string{capoa.ClusterDeploymentAnnotation: "tenant-namespace/control-plane"},
			expected: true,
		},
		{
			name:     "enqueues an absent-to-empty transition",
			new:      map[string]string{capoa.ClusterDeploymentAnnotation: ""},
			expected: true,
		},
		{
			name:     "enqueues an empty-to-absent transition",
			old:      map[string]string{capoa.ClusterDeploymentAnnotation: ""},
			expected: true,
		},
		{
			name:     "ignores an unchanged empty binding",
			old:      map[string]string{capoa.ClusterDeploymentAnnotation: ""},
			new:      map[string]string{capoa.ClusterDeploymentAnnotation: ""},
			expected: false,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			actual := managedClusterUpdate(event.UpdateEvent{
				ObjectOld: managedClusterForUpdateTest(testCase.old),
				ObjectNew: managedClusterForUpdateTest(testCase.new),
			})
			if actual != testCase.expected {
				t.Fatalf("expected %t, got %t", testCase.expected, actual)
			}
		})
	}
}

func managedClusterForUpdateTest(annotations map[string]string) *clusterv1.ManagedCluster {
	return &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test",
			Annotations: annotations,
		},
	}
}
