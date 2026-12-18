// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package managedcluster

import (
	"context"
	"testing"

	asv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"github.com/openshift/library-go/pkg/operator/events/eventstesting"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	addonv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/stolostron/managedcluster-import-controller/pkg/constants"
	"github.com/stolostron/managedcluster-import-controller/pkg/helpers"
)

var (
	testscheme = scheme.Scheme
	now        = metav1.Now()
)

func init() {
	testscheme.AddKnownTypes(clusterv1.SchemeGroupVersion, &clusterv1.ManagedCluster{})
	testscheme.AddKnownTypes(hivev1.SchemeGroupVersion, &hivev1.ClusterDeployment{})
	testscheme.AddKnownTypes(schema.GroupVersion{Group: asv1beta1.GroupVersion.Group, Version: asv1beta1.GroupVersion.Version}, &asv1beta1.InfraEnvList{})
	testscheme.AddKnownTypes(schema.GroupVersion{Group: asv1beta1.GroupVersion.Group, Version: asv1beta1.GroupVersion.Version}, &asv1beta1.InfraEnv{})
	testscheme.AddKnownTypes(schema.GroupVersion{Group: addonv1alpha1.GroupVersion.Group, Version: addonv1alpha1.GroupVersion.Version}, &addonv1alpha1.ManagedClusterAddOnList{})
	testscheme.AddKnownTypes(schema.GroupVersion{Group: addonv1alpha1.GroupVersion.Group, Version: addonv1alpha1.GroupVersion.Version}, &addonv1alpha1.ManagedClusterAddOn{})
}

func TestEnsureAddonHostingAnnotation(t *testing.T) {
	cases := []struct {
		name             string
		annotations      map[string]string
		expectModified   bool
		expectAnnotation string // expected value of addon hosting-cluster-name annotation; empty means should be absent
	}{
		{
			name:           "nil annotations",
			annotations:    nil,
			expectModified: false,
		},
		{
			name:           "no relevant annotations",
			annotations:    map[string]string{"foo": "bar"},
			expectModified: false,
		},
		{
			name: "enable-hosted-mode-addons is not true",
			annotations: map[string]string{
				constants.AddonEnableHostedModeAnnotation: "false",
				constants.KlusterletDeployModeAnnotation:  "Hosted",
				constants.HostingClusterNameAnnotation:    "hosting-cluster",
			},
			expectModified: false,
		},
		{
			name: "missing enable-hosted-mode-addons annotation",
			annotations: map[string]string{
				constants.KlusterletDeployModeAnnotation: "Hosted",
				constants.HostingClusterNameAnnotation:   "hosting-cluster",
			},
			expectModified: false,
		},
		{
			name: "klusterlet deploy mode is not hosted",
			annotations: map[string]string{
				constants.AddonEnableHostedModeAnnotation: "true",
				constants.KlusterletDeployModeAnnotation:  "Default",
				constants.HostingClusterNameAnnotation:    "hosting-cluster",
			},
			expectModified: false,
		},
		{
			name: "missing klusterlet deploy mode annotation",
			annotations: map[string]string{
				constants.AddonEnableHostedModeAnnotation: "true",
				constants.HostingClusterNameAnnotation:    "hosting-cluster",
			},
			expectModified: false,
		},
		{
			name: "missing hosting cluster name annotation",
			annotations: map[string]string{
				constants.AddonEnableHostedModeAnnotation: "true",
				constants.KlusterletDeployModeAnnotation:  "Hosted",
			},
			expectModified: false,
		},
		{
			name: "empty hosting cluster name",
			annotations: map[string]string{
				constants.AddonEnableHostedModeAnnotation: "true",
				constants.KlusterletDeployModeAnnotation:  "Hosted",
				constants.HostingClusterNameAnnotation:    "",
			},
			expectModified: false,
		},
		{
			name: "all conditions met with Hosted mode",
			annotations: map[string]string{
				constants.AddonEnableHostedModeAnnotation: "true",
				constants.KlusterletDeployModeAnnotation:  "Hosted",
				constants.HostingClusterNameAnnotation:    "hosting-cluster",
			},
			expectModified:   true,
			expectAnnotation: "hosting-cluster",
		},
		{
			name: "all conditions met with SingletonHosted mode",
			annotations: map[string]string{
				constants.AddonEnableHostedModeAnnotation: "true",
				constants.KlusterletDeployModeAnnotation:  "SingletonHosted",
				constants.HostingClusterNameAnnotation:    "my-hosting",
			},
			expectModified:   true,
			expectAnnotation: "my-hosting",
		},
		{
			name: "annotation already set with same value",
			annotations: map[string]string{
				constants.AddonEnableHostedModeAnnotation:     "true",
				constants.KlusterletDeployModeAnnotation:      "Hosted",
				constants.HostingClusterNameAnnotation:        "hosting-cluster",
				addonv1alpha1.HostingClusterNameAnnotationKey: "hosting-cluster",
			},
			expectModified:   false,
			expectAnnotation: "hosting-cluster",
		},
		{
			name: "annotation already set with different value",
			annotations: map[string]string{
				constants.AddonEnableHostedModeAnnotation:     "true",
				constants.KlusterletDeployModeAnnotation:      "Hosted",
				constants.HostingClusterNameAnnotation:        "new-hosting",
				addonv1alpha1.HostingClusterNameAnnotationKey: "old-hosting",
			},
			expectModified:   true,
			expectAnnotation: "new-hosting",
		},
		{
			name: "remove annotation when enable-hosted-mode-addons is not true",
			annotations: map[string]string{
				constants.AddonEnableHostedModeAnnotation:     "false",
				constants.KlusterletDeployModeAnnotation:      "Hosted",
				constants.HostingClusterNameAnnotation:        "hosting-cluster",
				addonv1alpha1.HostingClusterNameAnnotationKey: "hosting-cluster",
			},
			expectModified: true,
		},
		{
			name: "remove annotation when cluster is not hosted",
			annotations: map[string]string{
				constants.AddonEnableHostedModeAnnotation:     "true",
				constants.KlusterletDeployModeAnnotation:      "Default",
				constants.HostingClusterNameAnnotation:        "hosting-cluster",
				addonv1alpha1.HostingClusterNameAnnotationKey: "hosting-cluster",
			},
			expectModified: true,
		},
		{
			name: "remove annotation when enable-hosted-mode-addons is missing",
			annotations: map[string]string{
				constants.KlusterletDeployModeAnnotation:      "Hosted",
				constants.HostingClusterNameAnnotation:        "hosting-cluster",
				addonv1alpha1.HostingClusterNameAnnotationKey: "hosting-cluster",
			},
			expectModified: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cluster := &clusterv1.ManagedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test",
					Annotations: c.annotations,
				},
			}

			modified := false
			ensureAddonHostingAnnotation(&modified, cluster)

			if modified != c.expectModified {
				t.Errorf("expected modified=%v, got %v", c.expectModified, modified)
			}

			if c.expectAnnotation != "" {
				got, ok := cluster.Annotations[addonv1alpha1.HostingClusterNameAnnotationKey]
				if !ok {
					t.Errorf("expected annotation %s to be set", addonv1alpha1.HostingClusterNameAnnotationKey)
				} else if got != c.expectAnnotation {
					t.Errorf("expected annotation value %q, got %q", c.expectAnnotation, got)
				}
			} else if cluster.Annotations != nil {
				if _, ok := cluster.Annotations[addonv1alpha1.HostingClusterNameAnnotationKey]; ok {
					t.Errorf("expected annotation %s to be absent", addonv1alpha1.HostingClusterNameAnnotationKey)
				}
			}
		})
	}
}

func TestEnsureCreateViaAnnotationAllowsCAPOA(t *testing.T) {
	managedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
			Annotations: map[string]string{
				constants.CreatedViaAnnotation: constants.CreatedViaCAPOA,
			},
		},
	}

	modified := false
	ensureCreateViaAnnotation(&modified, managedCluster)
	if modified {
		t.Error("expected the capoa-kubevirt created-via annotation to be preserved")
	}
	if managedCluster.Annotations[constants.CreatedViaAnnotation] != constants.CreatedViaCAPOA {
		t.Fatalf("expected created-via %q, got %q",
			constants.CreatedViaCAPOA, managedCluster.Annotations[constants.CreatedViaAnnotation])
	}
}

func TestReconcile(t *testing.T) {
	cases := []struct {
		name         string
		startObjs    []client.Object
		request      reconcile.Request
		validateFunc func(t *testing.T, runtimeClient client.Client)
	}{
		{
			name:      "no managed clusters",
			startObjs: []client.Object{},
			request: reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name: "test",
				},
			},
			validateFunc: func(t *testing.T, runtimeClient client.Client) {
				// do nothing
			},
		},
		{
			name: "managed cluster is created",
			startObjs: []client.Object{
				&clusterv1.ManagedCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test",
					},
				},
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test",
					},
				},
			},
			request: reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name: "test",
				},
			},
			validateFunc: func(t *testing.T, runtimeClient client.Client) {
				managedCluster := &clusterv1.ManagedCluster{}
				if err := runtimeClient.Get(context.TODO(), types.NamespacedName{Name: "test"}, managedCluster); err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				if len(managedCluster.Finalizers) != 1 {
					t.Errorf("expected one finalizer, but failed")
				}
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.TODO()
			kubeClient := kubefake.NewSimpleClientset()
			runtimeClient := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(c.startObjs...).
				WithStatusSubresource(c.startObjs...).Build()
			r := NewReconcileManagedCluster(
				runtimeClient,
				eventstesting.NewTestingEventRecorder(t),
				helpers.NewManagedClusterEventRecorder(ctx, kubeClient),
			)

			_, err := r.Reconcile(ctx, c.request)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			c.validateFunc(t, r.client)
		})
	}
}
