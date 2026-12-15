// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package clusterdeployment

import (
	"context"
	"strconv"
	"testing"
	"time"

	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"github.com/openshift/library-go/pkg/operator/events/eventstesting"
	apiconstants "github.com/stolostron/cluster-lifecycle-api/constants"
	"github.com/stolostron/managedcluster-import-controller/pkg/constants"
	"github.com/stolostron/managedcluster-import-controller/pkg/controller/clusterdeployment/capoa"
	"github.com/stolostron/managedcluster-import-controller/pkg/helpers"
	testinghelpers "github.com/stolostron/managedcluster-import-controller/pkg/helpers/testing"
	"github.com/stolostron/managedcluster-import-controller/pkg/source"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	workfake "open-cluster-management.io/api/client/work/clientset/versioned/fake"
	workinformers "open-cluster-management.io/api/client/work/informers/externalversions"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	workv1 "open-cluster-management.io/api/work/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var testscheme = scheme.Scheme

func init() {
	testscheme.AddKnownTypes(clusterv1.SchemeGroupVersion, &clusterv1.ManagedCluster{})
	testscheme.AddKnownTypes(hivev1.SchemeGroupVersion, &hivev1.ClusterDeployment{})
	testscheme.AddKnownTypes(hivev1.SchemeGroupVersion, &hivev1.ClusterDeploymentList{})
}

func TestReconcile(t *testing.T) {

	// if err := os.Setenv("KUBEBUILDER_ASSETS", "./../../../_output/kubebuilder/bin"); err != nil { // uncomment these lines to run the test locally
	// 	t.Fatal(err)
	// }

	apiServer := &envtest.Environment{}
	config, err := apiServer.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer apiServer.Stop()

	cases := []struct {
		name                            string
		objs                            []client.Object
		works                           []runtime.Object
		secrets                         []runtime.Object
		autoImportStrategy              string
		expectedErr                     bool
		expectedConditionReason         string
		expectedClusterDeployPause      bool // whether ClusterDeployment should be paused after reconcile
		expectedClusterDeployPauseOwner bool // whether ClusterDeployment should have the pause owner annotation
		expectedClusterDeployUnpause    bool // whether ClusterDeployment should not have the pause annotations after reconcile (unpaused or never paused)
		expectedClusterDeployObserved   bool // whether ClusterDeployment should have the managed cluster observed marker
		expectedCreatedVia              string
	}{
		{
			name:    "no clusterdeployment",
			objs:    []client.Object{},
			works:   []runtime.Object{},
			secrets: []runtime.Object{},
		},
		{
			name: "no cluster, previously imported - clusterdeployment should be paused",
			objs: []client.Object{
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
						Annotations: map[string]string{
							// a managed cluster was observed before and is now gone (detached)
							constants.HiveManagedClusterObservedAnnotation: constants.LabelValueTrue,
						},
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
					},
				},
			},
			works:                           []runtime.Object{},
			secrets:                         []runtime.Object{},
			expectedClusterDeployPause:      true,
			expectedClusterDeployPauseOwner: true,
		},
		{
			name: "no cluster, never imported - clusterdeployment should not be paused",
			objs: []client.Object{
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
					},
				},
			},
			works:                        []runtime.Object{},
			secrets:                      []runtime.Object{},
			expectedClusterDeployUnpause: true,
		},
		{
			name: "no cluster, unclaimed clusterpool stock - clusterdeployment should not be paused",
			objs: []client.Object{
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
						ClusterPoolRef: &hivev1.ClusterPoolReference{
							PoolName:  "test-pool",
							Namespace: "test-pool-ns",
						},
					},
				},
			},
			works:                        []runtime.Object{},
			secrets:                      []runtime.Object{},
			expectedClusterDeployUnpause: true,
		},
		{
			name: "no cluster, unclaimed clusterpool stock with pre-existing pause - pause left as-is",
			objs: []client.Object{
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
						Annotations: map[string]string{
							// a pause that predates this fix (no released product version
							// paused pool stock, so there is nothing to heal on upgrade);
							// the controller leaves it untouched
							constants.HiveSyncsetPauseAnnotation:      constants.LabelValueTrue,
							constants.HiveSyncsetPauseOwnerAnnotation: constants.LabelValueTrue,
						},
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
						ClusterPoolRef: &hivev1.ClusterPoolReference{
							PoolName:  "test-pool",
							Namespace: "test-pool-ns",
						},
					},
				},
			},
			works:                           []runtime.Object{},
			secrets:                         []runtime.Object{},
			expectedClusterDeployPause:      true,
			expectedClusterDeployPauseOwner: true,
		},
		{
			name: "no cluster, never imported - operator-set pause should be preserved",
			objs: []client.Object{
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
						Annotations: map[string]string{
							// pause set by operator (no owner annotation) should be preserved
							constants.HiveSyncsetPauseAnnotation: constants.LabelValueTrue,
						},
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
					},
				},
			},
			works:                      []runtime.Object{},
			secrets:                    []runtime.Object{},
			expectedClusterDeployPause: true,
		},
		{
			name: "cluster is being deleted - clusterdeployment should be paused",
			objs: []client.Object{
				func() *clusterv1.ManagedCluster {
					mc := testinghelpers.NewManagedClusterBuilder("test").Build()
					now := metav1.Now()
					mc.DeletionTimestamp = &now
					mc.Finalizers = []string{constants.ImportFinalizer}
					return mc
				}(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
					},
				},
			},
			works:                           []runtime.Object{},
			secrets:                         []runtime.Object{},
			expectedClusterDeployPause:      true,
			expectedClusterDeployPauseOwner: true,
			expectedClusterDeployObserved:   true,
		},
		{
			name: "cluster is being deleted - clusterdeployment already paused",
			objs: []client.Object{
				func() *clusterv1.ManagedCluster {
					mc := testinghelpers.NewManagedClusterBuilder("test").Build()
					now := metav1.Now()
					mc.DeletionTimestamp = &now
					mc.Finalizers = []string{constants.ImportFinalizer}
					return mc
				}(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
						Annotations: map[string]string{
							constants.HiveSyncsetPauseAnnotation:      constants.LabelValueTrue,
							constants.HiveSyncsetPauseOwnerAnnotation: constants.LabelValueTrue,
						},
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
					},
				},
			},
			works:                           []runtime.Object{},
			secrets:                         []runtime.Object{},
			expectedClusterDeployPause:      true,
			expectedClusterDeployPauseOwner: true,
			expectedClusterDeployObserved:   true,
		},
		{
			name: "cluster is being deleted - operator pause with alternative boolean not overwritten",
			objs: []client.Object{
				func() *clusterv1.ManagedCluster {
					mc := testinghelpers.NewManagedClusterBuilder("test").Build()
					now := metav1.Now()
					mc.DeletionTimestamp = &now
					mc.Finalizers = []string{constants.ImportFinalizer}
					return mc
				}(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
						Annotations: map[string]string{
							// Operator set pause with "True" (capitalized) - should be recognized
							// as already paused and not overwritten with our ownership marker
							constants.HiveSyncsetPauseAnnotation: "True",
						},
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
					},
				},
			},
			works:   []runtime.Object{},
			secrets: []runtime.Object{},
			// Pause should remain but we should NOT add owner marker since we didn't set it
			expectedClusterDeployPause:    true,
			expectedClusterDeployObserved: true,
		},
		{
			name: "cluster re-imported - clusterdeployment should be unpaused",
			objs: []client.Object{
				testinghelpers.NewManagedClusterBuilder("test").Build(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
						Annotations: map[string]string{
							constants.HiveSyncsetPauseAnnotation:      constants.LabelValueTrue,
							constants.HiveSyncsetPauseOwnerAnnotation: constants.LabelValueTrue,
						},
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
					},
				},
			},
			works: []runtime.Object{},
			secrets: []runtime.Object{
				testinghelpers.GetImportSecret("test"),
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "auto-import-secret",
						Namespace: "test",
					},
				},
			},
			expectedClusterDeployUnpause:  true,
			expectedClusterDeployObserved: true,
		},
		{
			name: "cluster re-imported - operator-set pause should be preserved",
			objs: []client.Object{
				testinghelpers.NewManagedClusterBuilder("test").Build(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
						Annotations: map[string]string{
							// Pause set by operator (no owner annotation) should be preserved
							constants.HiveSyncsetPauseAnnotation: constants.LabelValueTrue,
						},
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
					},
				},
			},
			works: []runtime.Object{},
			secrets: []runtime.Object{
				testinghelpers.GetImportSecret("test"),
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "auto-import-secret",
						Namespace: "test",
					},
				},
			},
			// Pause should NOT be removed since we didn't set it (no owner annotation)
			expectedClusterDeployPause:    true,
			expectedClusterDeployObserved: true,
		},
		{
			name: "auto import disabled",
			objs: []client.Object{
				testinghelpers.NewManagedClusterBuilder("test").
					WithAnnotations(apiconstants.DisableAutoImportAnnotation, "").Build(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
					},
				},
			},
			works: []runtime.Object{},
			secrets: []runtime.Object{
				testinghelpers.GetImportSecret("test"),
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "auto-import-secret",
						Namespace: "test",
					},
				},
			},
		},
		{
			name: "with ImportOnly strategy",
			objs: []client.Object{
				testinghelpers.NewManagedClusterBuilder("test").
					WithImportedCondition(true).Build(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
					},
				},
			},
			works: []runtime.Object{},
			secrets: []runtime.Object{
				testinghelpers.GetImportSecret("test"),
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "auto-import-secret",
						Namespace: "test",
					},
				},
			},
			autoImportStrategy:      apiconstants.AutoImportStrategyImportOnly,
			expectedErr:             false,
			expectedConditionReason: constants.ConditionReasonManagedClusterImported,
		},
		{
			name: "with ImportOnly strategy and immediate-import annotation",
			objs: []client.Object{
				testinghelpers.NewManagedClusterBuilder("test").
					WithAnnotations(apiconstants.AnnotationImmediateImport, "").
					WithImportedCondition(true).Build(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
						ClusterMetadata: &hivev1.ClusterMetadata{
							AdminKubeconfigSecretRef: corev1.LocalObjectReference{
								Name: "test",
							},
						},
					},
				},
			},
			works: []runtime.Object{
				&workv1.ManifestWork{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-klusterlet-crds",
						Namespace: "test",
						Labels: map[string]string{
							constants.KlusterletWorksLabel: "true",
						},
					},
				},
				&workv1.ManifestWork{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-klusterlet",
						Namespace: "test",
						Labels: map[string]string{
							constants.KlusterletWorksLabel: "true",
						},
					},
				},
			},
			secrets: []runtime.Object{
				testinghelpers.GetImportSecret("test"),
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
					Data: map[string][]byte{
						"token":  []byte(config.BearerToken),
						"server": []byte(config.Host),
					},
				},
			},
			autoImportStrategy:      apiconstants.AutoImportStrategyImportOnly,
			expectedErr:             true,
			expectedConditionReason: constants.ConditionReasonManagedClusterImportFailed,
		},
		{
			name: "with ImportOnly strategy and unempty immediate-import annotation",
			objs: []client.Object{
				testinghelpers.NewManagedClusterBuilder("test").
					WithAnnotations(apiconstants.AnnotationImmediateImport, "Completed").
					WithImportedCondition(true).Build(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
					},
				},
			},
			works: []runtime.Object{},
			secrets: []runtime.Object{
				testinghelpers.GetImportSecret("test"),
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "auto-import-secret",
						Namespace: "test",
					},
				},
			},
			autoImportStrategy:      apiconstants.AutoImportStrategyImportOnly,
			expectedErr:             false,
			expectedConditionReason: constants.ConditionReasonManagedClusterImported,
		},
		{
			name: "clusterdeployment is not installed",
			objs: []client.Object{
				testinghelpers.NewManagedClusterBuilder("test").Build(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
				},
			},
			works:   []runtime.Object{},
			secrets: []runtime.Object{},
		},
		{
			name: "clusterdeployment is not claimed",
			objs: []client.Object{
				testinghelpers.NewManagedClusterBuilder("test").Build(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed:      true,
						ClusterPoolRef: &hivev1.ClusterPoolReference{},
					},
				},
			},
			works:   []runtime.Object{},
			secrets: []runtime.Object{},
		},
		{
			name: "import cluster with auto-import secret",
			objs: []client.Object{
				testinghelpers.NewManagedClusterBuilder("test").Build(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
					},
				},
			},
			works: []runtime.Object{},
			secrets: []runtime.Object{
				testinghelpers.GetImportSecret("test"),
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "auto-import-secret",
						Namespace: "test",
					},
				},
			},
		},
		{
			name: "import cluster with clusterdeployment secret",
			objs: []client.Object{
				testinghelpers.NewManagedClusterBuilder("test").Build(),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
					Spec: hivev1.ClusterDeploymentSpec{
						Installed: true,
						ClusterMetadata: &hivev1.ClusterMetadata{
							AdminKubeconfigSecretRef: corev1.LocalObjectReference{
								Name: "test",
							},
						},
					},
				},
			},
			works: []runtime.Object{
				&workv1.ManifestWork{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-klusterlet-crds",
						Namespace: "test",
						Labels: map[string]string{
							constants.KlusterletWorksLabel: "true",
						},
					},
				},
				&workv1.ManifestWork{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-klusterlet",
						Namespace: "test",
						Labels: map[string]string{
							constants.KlusterletWorksLabel: "true",
						},
					},
				},
			},
			secrets: []runtime.Object{
				testinghelpers.GetImportSecret("test"),
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
					Data: map[string][]byte{
						"token":  []byte(config.BearerToken),
						"server": []byte(config.Host),
					},
				},
			},
			expectedErr:             true,
			expectedConditionReason: constants.ConditionReasonManagedClusterImportFailed,
		},
		{
			name: "import capoa cluster from its own clusterdeployment namespace",
			objs: []client.Object{
				managedClusterWithCAPOAReference("test", "tenant-namespace", "test"),
				&hivev1.ClusterDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "tenant-namespace",
						Labels: map[string]string{
							capoa.CAPIClusterNameLabel: "test",
						},
						OwnerReferences: []metav1.OwnerReference{{
							APIVersion: "controlplane.cluster.x-k8s.io/v1alpha3",
							Kind:       "OpenshiftAssistedControlPlane",
							Name:       "test",
						}},
					},
					Spec: hivev1.ClusterDeploymentSpec{
						ClusterName: "test",
						Installed:   true,
						ClusterMetadata: &hivev1.ClusterMetadata{
							AdminKubeconfigSecretRef: corev1.LocalObjectReference{
								Name: "test",
							},
						},
					},
				},
			},
			works: []runtime.Object{
				&workv1.ManifestWork{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-klusterlet-crds",
						Namespace: "test",
						Labels: map[string]string{
							constants.KlusterletWorksLabel: "true",
						},
					},
				},
				&workv1.ManifestWork{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-klusterlet",
						Namespace: "test",
						Labels: map[string]string{
							constants.KlusterletWorksLabel: "true",
						},
					},
				},
			},
			secrets: []runtime.Object{
				testinghelpers.GetImportSecret("test"),
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "tenant-namespace",
					},
					Data: map[string][]byte{
						"token":  []byte(config.BearerToken),
						"server": []byte(config.Host),
					},
				},
			},
			expectedErr:             true,
			expectedConditionReason: constants.ConditionReasonManagedClusterImportFailed,
			expectedCreatedVia:      constants.CreatedViaCAPOA,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset(c.secrets...)
			kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 10*time.Minute)
			secretInformer := kubeInformerFactory.Core().V1().Secrets().Informer()
			for _, secret := range c.secrets {
				secretInformer.GetStore().Add(secret)
			}

			workClient := workfake.NewSimpleClientset()
			workInformerFactory := workinformers.NewSharedInformerFactory(workClient, 10*time.Minute)
			workInformer := workInformerFactory.Work().V1().ManifestWorks().Informer()
			for _, work := range c.works {
				workInformer.GetStore().Add(work)
			}

			ctx := context.TODO()
			importConfigLister := testinghelpers.FakeImportControllerConfigLister("test", c.autoImportStrategy, "")
			r := NewReconcileClusterDeployment(
				fake.NewClientBuilder().WithScheme(testscheme).WithObjects(c.objs...).WithStatusSubresource(c.objs...).Build(),
				kubeClient,
				&source.InformerHolder{
					AutoImportSecretLister: kubeInformerFactory.Core().V1().Secrets().Lister(),
					ImportSecretLister:     kubeInformerFactory.Core().V1().Secrets().Lister(),
					KlusterletWorkLister:   workInformerFactory.Work().V1().ManifestWorks().Lister(),
				},
				eventstesting.NewTestingEventRecorder(t),
				helpers.NewManagedClusterEventRecorder(ctx, kubeClient),
				helpers.NewImportControllerConfig("test", importConfigLister,
					logf.Log.WithName("fake-import-controller-config")),
			)

			_, err := r.Reconcile(context.TODO(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "test"}})
			if c.expectedErr && err == nil {
				t.Errorf("name: %v, expected error, but failed", c.name)
			}
			if !c.expectedErr && err != nil {
				t.Errorf("name: %v, unexpected error: %v", c.name, err)
			}

			if c.expectedConditionReason != "" {
				managedCluster := &clusterv1.ManagedCluster{}
				err = r.client.Get(context.TODO(), types.NamespacedName{Name: "test"}, managedCluster)
				if err != nil {
					t.Errorf("name %v : get managed cluster error: %v", c.name, err)
				}

				if c.expectedCreatedVia != "" {
					managedCluster := &clusterv1.ManagedCluster{}
					err = r.client.Get(context.TODO(), types.NamespacedName{Name: "test"}, managedCluster)
					if err != nil {
						t.Errorf("name %v : get managed cluster error: %v", c.name, err)
					} else if managedCluster.Annotations[constants.CreatedViaAnnotation] != c.expectedCreatedVia {
						t.Errorf("name %v: expected created-via %q, got %q",
							c.name, c.expectedCreatedVia, managedCluster.Annotations[constants.CreatedViaAnnotation])
					}
				}
				condition := meta.FindStatusCondition(
					managedCluster.Status.Conditions,
					constants.ConditionManagedClusterImportSucceeded,
				)

				if condition != nil && condition.Reason != c.expectedConditionReason {
					t.Errorf("name %v : expect condition reason %s, got %s, message: %s",
						c.name, c.expectedConditionReason, condition.Reason, condition.Message)
				}
			}

			// Verify ClusterDeployment pause annotation
			if c.expectedClusterDeployPause {
				cd := &hivev1.ClusterDeployment{}
				err = r.client.Get(context.TODO(), types.NamespacedName{Name: "test", Namespace: "test"}, cd)
				if err != nil {
					t.Errorf("name %v : get clusterdeployment error: %v", c.name, err)
				} else {
					pauseVal, hasPause := cd.Annotations[constants.HiveSyncsetPauseAnnotation]
					// Use strconv.ParseBool to match Hive's boolean parsing semantics
					paused, parseErr := strconv.ParseBool(pauseVal)
					if !hasPause || parseErr != nil || !paused {
						t.Errorf("name %v : expected ClusterDeployment to have %s with truthy value, got: %v",
							c.name, constants.HiveSyncsetPauseAnnotation, cd.Annotations)
					}
					// Verify owner annotation presence matches expectation
					_, hasOwner := cd.Annotations[constants.HiveSyncsetPauseOwnerAnnotation]
					if c.expectedClusterDeployPauseOwner {
						ownerVal := cd.Annotations[constants.HiveSyncsetPauseOwnerAnnotation]
						if !hasOwner || ownerVal != constants.LabelValueTrue {
							t.Errorf("name %v : expected ClusterDeployment to have %s=true annotation, got: %v",
								c.name, constants.HiveSyncsetPauseOwnerAnnotation, cd.Annotations)
						}
					} else {
						// For operator-set pauses, verify no ownership annotation is present
						if hasOwner {
							t.Errorf("name %v : expected ClusterDeployment to NOT have %s annotation (operator-set pause), got: %v",
								c.name, constants.HiveSyncsetPauseOwnerAnnotation, cd.Annotations)
						}
					}
				}
			}

			// Verify ClusterDeployment managed cluster observed marker
			if c.expectedClusterDeployObserved {
				cd := &hivev1.ClusterDeployment{}
				err = r.client.Get(context.TODO(), types.NamespacedName{Name: "test", Namespace: "test"}, cd)
				if err != nil {
					t.Errorf("name %v : get clusterdeployment error: %v", c.name, err)
				} else if _, hasObserved := cd.Annotations[constants.HiveManagedClusterObservedAnnotation]; !hasObserved {
					t.Errorf("name %v : expected ClusterDeployment to have %s annotation, got: %v",
						c.name, constants.HiveManagedClusterObservedAnnotation, cd.Annotations)
				}
			}

			// Verify ClusterDeployment unpause annotation removed
			if c.expectedClusterDeployUnpause {
				cd := &hivev1.ClusterDeployment{}
				err = r.client.Get(context.TODO(), types.NamespacedName{Name: "test", Namespace: "test"}, cd)
				if err != nil {
					t.Errorf("name %v : get clusterdeployment error: %v", c.name, err)
				} else {
					if _, hasPause := cd.Annotations[constants.HiveSyncsetPauseAnnotation]; hasPause {
						t.Errorf("name %v : expected ClusterDeployment to NOT have %s annotation after unpause, got: %v",
							c.name, constants.HiveSyncsetPauseAnnotation, cd.Annotations)
					}
					if _, hasOwner := cd.Annotations[constants.HiveSyncsetPauseOwnerAnnotation]; hasOwner {
						t.Errorf("name %v : expected ClusterDeployment to NOT have %s annotation after unpause, got: %v",
							c.name, constants.HiveSyncsetPauseOwnerAnnotation, cd.Annotations)
					}
				}
			}
		})
	}
}

func TestGetClusterDeploymentForCAPOARequiresManagedClusterReference(t *testing.T) {
	clusterDeployment := &hivev1.ClusterDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "control-plane",
			Namespace: "attacker-namespace",
			Labels: map[string]string{
				capoa.CAPIClusterNameLabel: "test",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "controlplane.cluster.x-k8s.io/v1alpha3",
				Kind:       "OpenshiftAssistedControlPlane",
			}},
		},
	}
	r := &ReconcileClusterDeployment{
		client: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(clusterDeployment).Build(),
	}

	_, err := r.getClusterDeployment(context.Background(), "test", testinghelpers.NewManagedClusterBuilder("test").Build())
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected not found without an authorized reference, got %v", err)
	}
}

func TestReconcilePausesObservedCAPOAClusterDeploymentWhenManagedClusterMissing(t *testing.T) {
	clusterDeployment := clusterDeploymentForLookupTest("tenant-namespace", "control-plane", "test", true, true)
	clusterDeployment.Spec.Installed = true

	reconciler := &ReconcileClusterDeployment{
		client:   fake.NewClientBuilder().WithScheme(testscheme).WithObjects(clusterDeployment).Build(),
		recorder: eventstesting.NewTestingEventRecorder(t),
	}

	_, err := reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "test"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	found := &hivev1.ClusterDeployment{}
	if err := reconciler.client.Get(context.Background(),
		types.NamespacedName{Namespace: clusterDeployment.Namespace, Name: clusterDeployment.Name}, found); err != nil {
		t.Fatalf("unexpected error getting cluster deployment: %v", err)
	}
	if value, ok := found.Annotations[constants.HiveSyncsetPauseAnnotation]; !ok {
		t.Fatalf("expected ClusterDeployment to have %s, got: %v",
			constants.HiveSyncsetPauseAnnotation, found.Annotations)
	} else if paused, parseErr := strconv.ParseBool(value); parseErr != nil || !paused {
		t.Fatalf("expected %s to be truthy, got %q: %v",
			constants.HiveSyncsetPauseAnnotation, value, parseErr)
	}
}

func TestReconcilePrioritizesObservedCAPOAOverLegacyDeploymentWhenManagedClusterMissing(t *testing.T) {
	capoaClusterDeployment := clusterDeploymentForLookupTest("tenant-namespace", "control-plane", "test", true, true)
	capoaClusterDeployment.Spec.Installed = true
	legacyClusterDeployment := &hivev1.ClusterDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: hivev1.ClusterDeploymentSpec{
			Installed: true,
		},
	}

	reconciler := &ReconcileClusterDeployment{
		client: fake.NewClientBuilder().WithScheme(testscheme).
			WithObjects(capoaClusterDeployment, legacyClusterDeployment).Build(),
		recorder: eventstesting.NewTestingEventRecorder(t),
	}

	_, err := reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "test"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	found := &hivev1.ClusterDeployment{}
	if err := reconciler.client.Get(context.Background(),
		types.NamespacedName{Namespace: capoaClusterDeployment.Namespace, Name: capoaClusterDeployment.Name}, found); err != nil {
		t.Fatalf("unexpected error getting CAPOA cluster deployment: %v", err)
	}
	if value, ok := found.Annotations[constants.HiveSyncsetPauseAnnotation]; !ok {
		t.Fatalf("expected CAPOA ClusterDeployment to have %s, got: %v",
			constants.HiveSyncsetPauseAnnotation, found.Annotations)
	} else if paused, parseErr := strconv.ParseBool(value); parseErr != nil || !paused {
		t.Fatalf("expected CAPOA %s to be truthy, got %q: %v",
			constants.HiveSyncsetPauseAnnotation, value, parseErr)
	}

	foundLegacy := &hivev1.ClusterDeployment{}
	if err := reconciler.client.Get(context.Background(),
		types.NamespacedName{Namespace: legacyClusterDeployment.Namespace, Name: legacyClusterDeployment.Name}, foundLegacy); err != nil {
		t.Fatalf("unexpected error getting legacy cluster deployment: %v", err)
	}
	if _, ok := foundLegacy.Annotations[constants.HiveSyncsetPauseAnnotation]; ok {
		t.Fatalf("expected legacy ClusterDeployment not to be paused, got: %v", foundLegacy.Annotations)
	}
}

func clusterDeploymentForLookupTest(
	namespace, name, clusterName string,
	observed bool,
	owned bool,
) *hivev1.ClusterDeployment {
	annotations := map[string]string{}
	if observed {
		annotations[constants.HiveManagedClusterObservedAnnotation] = constants.LabelValueTrue
	}

	ownerReferences := []metav1.OwnerReference{{
		APIVersion: "controlplane.cluster.x-k8s.io/v1alpha3",
		Kind:       "OpenshiftAssistedControlPlane",
		Name:       name,
	}}
	if !owned {
		ownerReferences = nil
	}

	return &hivev1.ClusterDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Annotations: annotations,
			Labels: map[string]string{
				capoa.CAPIClusterNameLabel: clusterName,
			},
			OwnerReferences: ownerReferences,
		},
		Spec: hivev1.ClusterDeploymentSpec{ClusterName: clusterName},
	}
}

func managedClusterWithCAPOAReference(clusterName, namespace, name string) *clusterv1.ManagedCluster {
	managedCluster := testinghelpers.NewManagedClusterBuilder(clusterName).Build()
	managedCluster.Annotations[capoa.ClusterDeploymentAnnotation] = namespace + "/" + name
	return managedCluster
}
