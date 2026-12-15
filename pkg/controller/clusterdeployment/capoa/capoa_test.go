// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package capoa

import (
	"context"
	"testing"

	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"github.com/stolostron/managedcluster-import-controller/pkg/constants"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var testscheme = scheme.Scheme

func init() {
	testscheme.AddKnownTypes(hivev1.SchemeGroupVersion, &hivev1.ClusterDeployment{})
	testscheme.AddKnownTypes(hivev1.SchemeGroupVersion, &hivev1.ClusterDeploymentList{})
}

func TestIsBound(t *testing.T) {
	if IsBound(nil) {
		t.Fatal("expected nil managed cluster not to be bound")
	}
	if IsBound(&clusterv1.ManagedCluster{}) {
		t.Fatal("expected managed cluster without annotation not to be bound")
	}

	managedCluster := &clusterv1.ManagedCluster{}
	managedCluster.Annotations = map[string]string{ClusterDeploymentAnnotation: "namespace/name"}
	if !IsBound(managedCluster) {
		t.Fatal("expected annotated managed cluster to be bound")
	}
}

func TestGetBoundClusterDeployment(t *testing.T) {
	cases := []struct {
		name           string
		objects        []client.Object
		annotation     string
		bound          bool
		expectNotFound bool
		expectError    bool
		expected       types.NamespacedName
	}{
		{
			name:       "resolves the authorized deployment",
			objects:    []client.Object{newClusterDeployment("tenant-namespace", "control-plane", "test", true)},
			annotation: "tenant-namespace/control-plane",
			bound:      true,
			expected:   types.NamespacedName{Namespace: "tenant-namespace", Name: "control-plane"},
		},
		{
			name:           "returns not found when the deployment is missing",
			objects:        []client.Object{},
			annotation:     "tenant-namespace/control-plane",
			bound:          true,
			expectNotFound: true,
		},
		{
			name:           "requires CAPOA ownership",
			objects:        []client.Object{newClusterDeployment("tenant-namespace", "control-plane", "test", false)},
			annotation:     "tenant-namespace/control-plane",
			bound:          true,
			expectNotFound: true,
		},
		{
			name: "requires a matching CAPI cluster-name label",
			objects: []client.Object{
				func() *hivev1.ClusterDeployment {
					clusterDeployment := newClusterDeployment("tenant-namespace", "control-plane", "different-cluster", true)
					return clusterDeployment
				}(),
			},
			annotation:     "tenant-namespace/control-plane",
			bound:          true,
			expectNotFound: true,
		},
		{
			name:        "rejects a malformed reference",
			annotation:  "tenant-namespace/control-plane/extra",
			bound:       true,
			expectError: true,
		},
		{
			name:           "requires a binding annotation",
			expectNotFound: true,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			managedCluster := &clusterv1.ManagedCluster{}
			if testCase.bound {
				managedCluster.Annotations = map[string]string{ClusterDeploymentAnnotation: testCase.annotation}
			}

			found, err := GetBoundClusterDeployment(
				context.Background(),
				fake.NewClientBuilder().WithScheme(testscheme).WithObjects(testCase.objects...).Build(),
				managedCluster,
				"test",
			)
			if testCase.expectNotFound {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("expected not found, got %v", err)
				}
				return
			}
			if testCase.expectError {
				if err == nil || apierrors.IsNotFound(err) {
					t.Fatalf("expected a validation error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if found.Name != testCase.expected.Name || found.Namespace != testCase.expected.Namespace {
				t.Fatalf("expected %s/%s, got %s/%s",
					testCase.expected.Namespace, testCase.expected.Name, found.Namespace, found.Name)
			}
		})
	}
}

func TestFindObservedClusterDeployment(t *testing.T) {
	cases := []struct {
		name            string
		objects         []client.Object
		expected        types.NamespacedName
		expectNotFound  bool
		expectAmbiguous bool
	}{
		{
			name: "resolves an observed CAPOA deployment",
			objects: []client.Object{
				newObservedClusterDeployment("tenant-namespace", "control-plane", "test", true, true),
			},
			expected: types.NamespacedName{Namespace: "tenant-namespace", Name: "control-plane"},
		},
		{
			name: "requires the observed marker",
			objects: []client.Object{
				newObservedClusterDeployment("tenant-namespace", "control-plane", "test", false, true),
			},
			expectNotFound: true,
		},
		{
			name: "requires CAPOA ownership",
			objects: []client.Object{
				newObservedClusterDeployment("tenant-namespace", "control-plane", "test", true, false),
			},
			expectNotFound: true,
		},
		{
			name: "rejects ambiguous matches",
			objects: []client.Object{
				newObservedClusterDeployment("tenant-namespace", "control-plane", "test", true, true),
				newObservedClusterDeployment("other-tenant-namespace", "other-control-plane", "test", true, true),
			},
			expectAmbiguous: true,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			found, err := FindObservedClusterDeployment(
				context.Background(),
				fake.NewClientBuilder().WithScheme(testscheme).WithObjects(testCase.objects...).Build(),
				"test",
			)
			if testCase.expectNotFound {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("expected not found, got %v", err)
				}
				return
			}
			if testCase.expectAmbiguous {
				if err == nil || apierrors.IsNotFound(err) {
					t.Fatalf("expected an ambiguity error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if found.Name != testCase.expected.Name || found.Namespace != testCase.expected.Namespace {
				t.Fatalf("expected %s/%s, got %s/%s",
					testCase.expected.Namespace, testCase.expected.Name, found.Namespace, found.Name)
			}
		})
	}
}

func TestReconcileRequest(t *testing.T) {
	capoaRequest := ReconcileRequest(&hivev1.ClusterDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "control-plane",
			Namespace: "tenant-namespace",
			Labels: map[string]string{
				CAPIClusterNameLabel: "test",
			},
			OwnerReferences: []metav1.OwnerReference{ownerReference("control-plane")},
		},
	})
	if capoaRequest != (reconcile.Request{NamespacedName: types.NamespacedName{Name: "test"}}) {
		t.Fatalf("expected CAPOA request for test, got %#v", capoaRequest)
	}

	legacyRequest := ReconcileRequest(&hivev1.ClusterDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hive-deployment",
			Namespace: "hive-namespace",
			Labels: map[string]string{
				CAPIClusterNameLabel: "different-cluster",
			},
		},
	})
	if legacyRequest != (reconcile.Request{NamespacedName: types.NamespacedName{Name: "hive-namespace"}}) {
		t.Fatalf("expected legacy request for hive-namespace, got %#v", legacyRequest)
	}
}

func newClusterDeployment(namespace, name, clusterName string, owned bool) *hivev1.ClusterDeployment {
	var ownerReferences []metav1.OwnerReference
	if owned {
		ownerReferences = []metav1.OwnerReference{ownerReference(name)}
	}

	return &hivev1.ClusterDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       namespace,
			Labels:          map[string]string{CAPIClusterNameLabel: clusterName},
			OwnerReferences: ownerReferences,
		},
		Spec: hivev1.ClusterDeploymentSpec{ClusterName: clusterName},
	}
}

func ownerReference(name string) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: ownerGroup + "/v1alpha3",
		Kind:       ownerKind,
		Name:       name,
	}
}

func newObservedClusterDeployment(namespace, name, clusterName string, observed, owned bool) *hivev1.ClusterDeployment {
	clusterDeployment := newClusterDeployment(namespace, name, clusterName, owned)
	if observed {
		clusterDeployment.Annotations = map[string]string{
			constants.HiveManagedClusterObservedAnnotation: constants.LabelValueTrue,
		}
	}
	return clusterDeployment
}
