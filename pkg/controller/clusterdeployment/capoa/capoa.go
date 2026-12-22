// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

// Package capoa contains the CAPOA-specific ClusterDeployment binding rules used
// by the Hive import controller.
package capoa

import (
	"context"
	"fmt"
	"strings"

	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"github.com/stolostron/managedcluster-import-controller/pkg/constants"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// ClusterDeploymentAnnotation binds a ManagedCluster to the exact Hive
	// ClusterDeployment created by CAPOA.
	ClusterDeploymentAnnotation = "import.open-cluster-management.io/capoa-cluster-deployment"

	// CAPIClusterNameLabel is the CAPI label that carries the logical cluster name.
	CAPIClusterNameLabel = "cluster.x-k8s.io/cluster-name"
)

const (
	ownerGroup = "controlplane.cluster.x-k8s.io"
	ownerKind  = "OpenshiftAssistedControlPlane"
)

// IsBound reports whether a ManagedCluster explicitly references a CAPOA
// ClusterDeployment.
func IsBound(managedCluster *clusterv1.ManagedCluster) bool {
	if managedCluster == nil {
		return false
	}
	_, ok := managedCluster.Annotations[ClusterDeploymentAnnotation]
	return ok
}

// GetBoundClusterDeployment returns the CAPOA ClusterDeployment referenced by
// the ManagedCluster. A mismatched owner or CAPI cluster-name label is treated
// as not found so an unauthorized reference cannot select another deployment.
func GetBoundClusterDeployment(
	ctx context.Context,
	reader client.Reader,
	managedCluster *clusterv1.ManagedCluster,
	clusterName string,
) (*hivev1.ClusterDeployment, error) {
	if !IsBound(managedCluster) {
		return nil, errors.NewNotFound(hivev1.Resource("managedclusters"), clusterName)
	}

	reference, err := clusterDeploymentReference(managedCluster)
	if err != nil {
		return nil, err
	}

	clusterDeployment := &hivev1.ClusterDeployment{}
	if err := reader.Get(ctx, reference, clusterDeployment); err != nil {
		return nil, err
	}
	if !IsClusterDeployment(clusterDeployment) ||
		clusterDeployment.Labels[CAPIClusterNameLabel] != clusterName {
		return nil, errors.NewNotFound(hivev1.Resource("clusterdeployments"), reference.Name)
	}

	return clusterDeployment, nil
}

// FindObservedClusterDeployment returns the single CAPOA ClusterDeployment that
// was previously associated with a ManagedCluster. It is intended only for
// cleanup after the ManagedCluster has been deleted; it never authorizes a new
// import.
func FindObservedClusterDeployment(
	ctx context.Context,
	reader client.Reader,
	clusterName string,
) (*hivev1.ClusterDeployment, error) {
	clusterDeployments := &hivev1.ClusterDeploymentList{}
	if err := reader.List(ctx, clusterDeployments,
		client.MatchingLabels{CAPIClusterNameLabel: clusterName}); err != nil {
		return nil, err
	}

	var matches []hivev1.ClusterDeployment
	for index := range clusterDeployments.Items {
		clusterDeployment := &clusterDeployments.Items[index]
		if !IsClusterDeployment(clusterDeployment) {
			continue
		}
		if _, observed := clusterDeployment.Annotations[constants.HiveManagedClusterObservedAnnotation]; !observed {
			continue
		}
		matches = append(matches, *clusterDeployment)
	}

	if len(matches) == 0 {
		return nil, errors.NewNotFound(hivev1.Resource("clusterdeployments"), clusterName)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("multiple observed CAPOA ClusterDeployments match cluster %s", clusterName)
	}

	return &matches[0], nil
}

func clusterDeploymentReference(managedCluster *clusterv1.ManagedCluster) (types.NamespacedName, error) {
	value := managedCluster.Annotations[ClusterDeploymentAnnotation]
	namespace, name, found := strings.Cut(value, "/")
	if !found || namespace == "" || name == "" || strings.Contains(name, "/") {
		return types.NamespacedName{}, fmt.Errorf(
			"invalid %s annotation %q on managed cluster %s; expected <namespace>/<name>",
			ClusterDeploymentAnnotation, value, managedCluster.Name)
	}

	return types.NamespacedName{Namespace: namespace, Name: name}, nil
}

// IsClusterDeployment reports whether Hive's ClusterDeployment is owned by a
// CAPOA OpenshiftAssistedControlPlane.
func IsClusterDeployment(clusterDeployment *hivev1.ClusterDeployment) bool {
	for _, ownerReference := range clusterDeployment.OwnerReferences {
		ownerGroupVersion, err := schema.ParseGroupVersion(ownerReference.APIVersion)
		if err != nil {
			continue
		}
		if ownerGroupVersion.Group == ownerGroup && ownerReference.Kind == ownerKind {
			return true
		}
	}
	return false
}

// ReconcileRequest maps a ClusterDeployment event to its associated
// ManagedCluster. CAPOA deployments can live outside a namespace named after
// the managed cluster, so their CAPI cluster-name label takes precedence.
func ReconcileRequest(object client.Object) reconcile.Request {
	clusterDeployment, ok := object.(*hivev1.ClusterDeployment)
	if !ok {
		return reconcile.Request{}
	}

	clusterName := clusterDeployment.Namespace
	if IsClusterDeployment(clusterDeployment) {
		label, ok := clusterDeployment.Labels[CAPIClusterNameLabel]
		if ok && label != "" {
			clusterName = label
		}
	}
	return reconcile.Request{NamespacedName: types.NamespacedName{Name: clusterName}}
}
