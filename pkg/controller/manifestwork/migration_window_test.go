// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package manifestwork

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/openshift/library-go/pkg/operator/events/eventstesting"
	"github.com/stolostron/managedcluster-import-controller/pkg/constants"
	"github.com/stolostron/managedcluster-import-controller/pkg/helpers"
	testinghelpers "github.com/stolostron/managedcluster-import-controller/pkg/helpers/testing"
	"github.com/stolostron/managedcluster-import-controller/pkg/source"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/events"
	operatorfake "open-cluster-management.io/api/client/operator/clientset/versioned/fake"
	workfake "open-cluster-management.io/api/client/work/clientset/versioned/fake"
	workinformers "open-cluster-management.io/api/client/work/informers/externalversions"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	workv1 "open-cluster-management.io/api/work/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Exercise the public reconciler: an explicit request must not unlock the operator
// deployment alongside the migration credentials and Klusterlet configuration.
func TestMigrationWindowScopesWritableResources(t *testing.T) {
	rejectedMigrationWindows.reset()
	ctx := context.Background()
	cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
		Name: "test", Finalizers: []string{constants.ManifestWorkFinalizer},
		Annotations: map[string]string{
			"import.open-cluster-management.io/disable-auto-import":           "",
			"global-hub.open-cluster-management.io/allow-manifestwork-update": "true",
		},
	}}
	work := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
		Name: "test-klusterlet", Namespace: "test", UID: types.UID("original-work"), Generation: 1,
		Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
	}}
	for _, raw := range []string{
		`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"dGFyZ2V0"}}`,
		`{"apiVersion":"operator.open-cluster-management.io/v1","kind":"Klusterlet","metadata":{"name":"klusterlet"},"spec":{"registrationConfiguration":{"featureGates":[{"feature":"MultipleHubs","mode":"Enable"}],"bootstrapKubeConfigs":{"type":"LocalSecrets","localSecretsConfig":{"kubeConfigSecrets":[{"name":"bootstrap-target"}]}}}}}`,
		`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"klusterlet","namespace":"open-cluster-management"}}`,
	} {
		work.Spec.Workload.Manifests = append(work.Spec.Workload.Manifests, workv1.Manifest{RawExtension: runtime.RawExtension{Raw: []byte(raw)}})
	}
	work.Spec.ManifestConfigs = buildManifestConfigs(cluster, work.Spec.Workload.Manifests)
	payload, err := json.Marshal(work.Spec.Workload)
	if err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(map[string]string{
		"version": "v1", "migrationID": "migration-1", "workUID": string(work.UID),
		"payloadSHA256": fmt.Sprintf("%x", sha256.Sum256(payload)), "bootstrapSecret": "bootstrap-target",
		"expiresAt": time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	cluster.Annotations["global-hub.open-cluster-management.io/migration-work-request"] = string(request)
	kube := kubefake.NewSimpleClientset()
	secrets := informers.NewSharedInformerFactory(kube, 0)
	works := workfake.NewSimpleClientset(work)
	factory := workinformers.NewSharedInformerFactory(works, 0)
	informer := factory.Work().V1().ManifestWorks()
	if err := informer.Informer().GetStore().Add(work.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	r := NewReconcileManifestWork(
		&helpers.ClientHolder{RuntimeClient: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(cluster).Build(),
			OperatorClient: operatorfake.NewSimpleClientset(), KubeClient: kube, WorkClient: works},
		&source.InformerHolder{ImportSecretLister: secrets.Core().V1().Secrets().Lister(), KlusterletWorkLister: informer.Lister()},
		testscheme, eventstesting.NewTestingEventRecorder(t), helpers.NewManagedClusterEventRecorder(ctx, kube),
	)
	result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}})
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter <= 30*time.Second {
		t.Errorf("expected RequeueAfter near expiresAt (~1m), got %s", result.RequeueAfter)
	}
	got, err := works.WorkV1().ManifestWorks(work.Namespace).Get(ctx, work.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Annotations["global-hub.open-cluster-management.io/migration-work-active"] != string(request) {
		t.Error("missing request-bound window acknowledgement")
	}
	deploymentProtected := false
	for _, config := range got.Spec.ManifestConfigs {
		readOnly := config.UpdateStrategy != nil && config.UpdateStrategy.Type == workv1.UpdateStrategyTypeReadOnly
		switch config.ResourceIdentifier.Resource {
		case "secrets", "klusterlets":
			if readOnly {
				t.Errorf("migration resource %s remained ReadOnly despite matching request", config.ResourceIdentifier.Resource)
			}
		case "deployments":
			deploymentProtected = readOnly
		}
	}
	if !deploymentProtected {
		t.Error("operator Deployment lost ReadOnly protection")
	}

	// Close with the informer still holding the original ReadOnly object. The
	// controller must not skip relocking based on stale cached configs.
	delete(cluster.Annotations, "global-hub.open-cluster-management.io/allow-manifestwork-update")
	if err := r.clientHolder.RuntimeClient.Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
		t.Fatal(err)
	}
	closed, err := works.WorkV1().ManifestWorks(work.Namespace).Get(ctx, work.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, config := range closed.Spec.ManifestConfigs {
		if config.UpdateStrategy == nil || config.UpdateStrategy.Type != workv1.UpdateStrategyTypeReadOnly {
			t.Error("closure left a writable resource")
		}
	}
	if closed.Annotations["global-hub.open-cluster-management.io/migration-work-closed"] != string(request) {
		t.Error("missing request-bound closure acknowledgement")
	}

	for _, tc := range []struct{ name, optIn, field, value string }{
		{"false opt-in", "false", "", ""},
		{"missing opt-in", "", "", ""},
		{"restored work UID", "true", "workUID", "other-work"},
		{"different payload", "true", "payloadSHA256", "bad-digest"},
		{"missing migration", "true", "migrationID", ""},
		{"unknown version", "true", "version", "v2"},
		{"expired request", "true", "expiresAt", "2000-01-01T00:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rejectedMigrationWindows.reset()
			var candidate map[string]string
			if err := json.Unmarshal(request, &candidate); err != nil {
				t.Fatal(err)
			}
			if tc.field != "" {
				candidate[tc.field] = tc.value
			}
			encoded, err := json.Marshal(candidate)
			if err != nil {
				t.Fatal(err)
			}
			cluster.Annotations["global-hub.open-cluster-management.io/allow-manifestwork-update"] = tc.optIn
			cluster.Annotations["global-hub.open-cluster-management.io/migration-work-request"] = string(encoded)
			if err := r.clientHolder.RuntimeClient.Update(ctx, cluster); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
				t.Fatal(err)
			}
			actual, err := works.WorkV1().ManifestWorks(work.Namespace).Get(ctx, work.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if actual.Annotations["global-hub.open-cluster-management.io/migration-work-active"] != "" {
				t.Error("invalid request was acknowledged")
			}
			for _, config := range actual.Spec.ManifestConfigs {
				if config.UpdateStrategy == nil || config.UpdateStrategy.Type != workv1.UpdateStrategyTypeReadOnly {
					t.Error("invalid request unlocked a resource")
				}
			}
		})
	}
}

func makeMigrationWorkPayload(manifests ...string) []workv1.Manifest {
	out := make([]workv1.Manifest, 0, len(manifests))
	for _, raw := range manifests {
		out = append(out, workv1.Manifest{RawExtension: runtime.RawExtension{Raw: []byte(raw)}})
	}
	return out
}

func makeMigrationRequestJSON(t *testing.T, work *workv1.ManifestWork, expiresAt time.Time) string {
	t.Helper()
	payload, err := json.Marshal(work.Spec.Workload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := json.Marshal(map[string]string{
		"version":         "v1",
		"migrationID":     "migration-1",
		"workUID":         string(work.UID),
		"payloadSHA256":   fmt.Sprintf("%x", sha256.Sum256(payload)),
		"bootstrapSecret": "bootstrap-target",
		"expiresAt":       expiresAt.UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(req)
}

func TestMigrationWindowUnknownManifestKindDoesNotPanic(t *testing.T) {
	rejectedMigrationWindows.reset()
	ctx := context.Background()
	cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
		Name: "test", Finalizers: []string{constants.ManifestWorkFinalizer},
		Annotations: map[string]string{
			"import.open-cluster-management.io/disable-auto-import":           "",
			"global-hub.open-cluster-management.io/allow-manifestwork-update": "true",
		},
	}}
	work := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
		Name: "test-klusterlet", Namespace: "test", UID: types.UID("work-proxy"), Generation: 1,
		Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
	}}
	work.Spec.Workload.Manifests = makeMigrationWorkPayload(
		`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"dGFyZ2V0"}}`,
		`{"apiVersion":"operator.open-cluster-management.io/v1","kind":"Klusterlet","metadata":{"name":"klusterlet"},"spec":{"registrationConfiguration":{"featureGates":[{"feature":"MultipleHubs","mode":"Enable"}],"bootstrapKubeConfigs":{"type":"LocalSecrets","localSecretsConfig":{"kubeConfigSecrets":[{"name":"bootstrap-target"}]}}}}}`,
		`{"apiVersion":"config.openshift.io/v1","kind":"Proxy","metadata":{"name":"cluster"}}`,
	)
	req := makeMigrationRequestJSON(t, work, time.Now().Add(time.Minute))
	cluster.Annotations["global-hub.open-cluster-management.io/migration-work-request"] = req

	kube := kubefake.NewSimpleClientset()
	secrets := informers.NewSharedInformerFactory(kube, 0)
	works := workfake.NewSimpleClientset(work)
	factory := workinformers.NewSharedInformerFactory(works, 0)
	informer := factory.Work().V1().ManifestWorks()
	if err := informer.Informer().GetStore().Add(work.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	recorder := events.NewFakeRecorder(10)
	r := NewReconcileManifestWork(
		&helpers.ClientHolder{RuntimeClient: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(cluster).Build(),
			OperatorClient: operatorfake.NewSimpleClientset(), KubeClient: kube, WorkClient: works},
		&source.InformerHolder{ImportSecretLister: secrets.Core().V1().Secrets().Lister(), KlusterletWorkLister: informer.Lister()},
		testscheme, eventstesting.NewTestingEventRecorder(t), recorder,
	)

	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
		t.Fatal(err)
	}
	got, err := works.WorkV1().ManifestWorks(work.Namespace).Get(ctx, work.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	proxyProtected := false
	for _, cfg := range got.Spec.ManifestConfigs {
		ro := cfg.UpdateStrategy != nil && cfg.UpdateStrategy.Type == workv1.UpdateStrategyTypeReadOnly
		if cfg.ResourceIdentifier.Resource == "proxies" {
			proxyProtected = ro
		}
	}
	if !proxyProtected {
		t.Error("unknown kind Proxy must remain ReadOnly when migration window opens")
	}

	// Close window; must not panic and must restore ReadOnly on all manifests including Proxy.
	delete(cluster.Annotations, "global-hub.open-cluster-management.io/allow-manifestwork-update")
	if err := r.clientHolder.RuntimeClient.Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
		t.Fatal(err)
	}
	closed, err := works.WorkV1().ManifestWorks(work.Namespace).Get(ctx, work.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(closed.Spec.ManifestConfigs) != 3 {
		t.Fatalf("expected 3 ReadOnly configs on closure, got %d", len(closed.Spec.ManifestConfigs))
	}
	for _, cfg := range closed.Spec.ManifestConfigs {
		if cfg.UpdateStrategy == nil || cfg.UpdateStrategy.Type != workv1.UpdateStrategyTypeReadOnly {
			t.Errorf("resource %s was not ReadOnly after closure", cfg.ResourceIdentifier.Resource)
		}
	}
}

func TestMigrationWindowCRDsRestoreExpiryAndPayloadReplacement(t *testing.T) {
	rejectedMigrationWindows.reset()
	ctx := context.Background()

	t.Run("CRD work stays ReadOnly while klusterlet window is open", func(t *testing.T) {
		rejectedMigrationWindows.reset()
		cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
			Name: "test", Finalizers: []string{constants.ManifestWorkFinalizer},
			Annotations: map[string]string{
				"import.open-cluster-management.io/disable-auto-import":           "",
				"global-hub.open-cluster-management.io/allow-manifestwork-update": "true",
			},
		}}
		klWork := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
			Name: "test-klusterlet", Namespace: "test", UID: types.UID("work-kl"), Generation: 1,
			Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
		}}
		klWork.Spec.Workload.Manifests = makeMigrationWorkPayload(
			`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"dGFyZ2V0"}}`,
			`{"apiVersion":"operator.open-cluster-management.io/v1","kind":"Klusterlet","metadata":{"name":"klusterlet"},"spec":{"registrationConfiguration":{"featureGates":[{"feature":"MultipleHubs","mode":"Enable"}],"bootstrapKubeConfigs":{"type":"LocalSecrets","localSecretsConfig":{"kubeConfigSecrets":[{"name":"bootstrap-target"}]}}}}}`,
		)
		crdWork := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
			Name: "test-klusterlet-crds", Namespace: "test", UID: types.UID("work-crd"), Generation: 1,
			Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
		}}
		crdWork.Spec.Workload.Manifests = makeMigrationWorkPayload(
			`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"klusterlets.operator.open-cluster-management.io"}}`,
		)
		cluster.Annotations["global-hub.open-cluster-management.io/migration-work-request"] = makeMigrationRequestJSON(t, klWork, time.Now().Add(time.Minute))

		kube := kubefake.NewSimpleClientset()
		secrets := informers.NewSharedInformerFactory(kube, 0)
		works := workfake.NewSimpleClientset(klWork, crdWork)
		factory := workinformers.NewSharedInformerFactory(works, 0)
		informer := factory.Work().V1().ManifestWorks()
		if err := informer.Informer().GetStore().Add(klWork.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		if err := informer.Informer().GetStore().Add(crdWork.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		r := NewReconcileManifestWork(
			&helpers.ClientHolder{RuntimeClient: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(cluster).Build(),
				OperatorClient: operatorfake.NewSimpleClientset(), KubeClient: kube, WorkClient: works},
			&source.InformerHolder{ImportSecretLister: secrets.Core().V1().Secrets().Lister(), KlusterletWorkLister: informer.Lister()},
			testscheme, eventstesting.NewTestingEventRecorder(t), events.NewFakeRecorder(10),
		)
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
			t.Fatal(err)
		}
		gotCRD, err := works.WorkV1().ManifestWorks("test").Get(ctx, "test-klusterlet-crds", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(gotCRD.Spec.ManifestConfigs) == 0 || gotCRD.Spec.ManifestConfigs[0].UpdateStrategy == nil ||
			gotCRD.Spec.ManifestConfigs[0].UpdateStrategy.Type != workv1.UpdateStrategyTypeReadOnly {
			t.Error("CRD work must stay ReadOnly while klusterlet window is open")
		}
	})

	t.Run("create path and second reconcile with copied annotations stay ReadOnly", func(t *testing.T) {
		rejectedMigrationWindows.reset()
		importSecret := testinghelpers.GetImportSecret("test")
		cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
			Name: "test", Finalizers: []string{constants.ManifestWorkFinalizer},
			Annotations: map[string]string{
				"import.open-cluster-management.io/disable-auto-import":           "",
				"global-hub.open-cluster-management.io/allow-manifestwork-update": "true",
				"global-hub.open-cluster-management.io/migration-work-request":    `{"version":"v1","migrationID":"m1","workUID":"old-backup-uid","payloadSHA256":"abc","bootstrapSecret":"bootstrap-target","expiresAt":"2099-01-01T00:00:00Z"}`,
			},
		}}
		kube := kubefake.NewSimpleClientset(importSecret)
		secrets := informers.NewSharedInformerFactory(kube, 0)
		if err := secrets.Core().V1().Secrets().Informer().GetStore().Add(importSecret); err != nil {
			t.Fatal(err)
		}
		works := workfake.NewSimpleClientset()
		factory := workinformers.NewSharedInformerFactory(works, 0)
		informer := factory.Work().V1().ManifestWorks()
		recorder := events.NewFakeRecorder(10)
		r := NewReconcileManifestWork(
			&helpers.ClientHolder{RuntimeClient: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(cluster).Build(),
				OperatorClient: operatorfake.NewSimpleClientset(), KubeClient: kube, WorkClient: works},
			&source.InformerHolder{ImportSecretLister: secrets.Core().V1().Secrets().Lister(), KlusterletWorkLister: informer.Lister()},
			testscheme, eventstesting.NewTestingEventRecorder(t), recorder,
		)
		// First reconcile creates works with ReadOnly.
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
			t.Fatal(err)
		}
		created, err := works.WorkV1().ManifestWorks("test").Get(ctx, "test-klusterlet", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		created.UID = types.UID("fresh-restored-uid")
		if _, err := works.WorkV1().ManifestWorks("test").Update(ctx, created, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := informer.Informer().GetStore().Add(created.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		// Second reconcile sees existing work with a different UID and must keep it ReadOnly and emit rejection.
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
			t.Fatal(err)
		}
		after, err := works.WorkV1().ManifestWorks("test").Get(ctx, "test-klusterlet", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(after.Spec.ManifestConfigs) == 0 {
			t.Fatal("expected ReadOnly configs after restore reconcile")
		}
		for _, cfg := range after.Spec.ManifestConfigs {
			if cfg.UpdateStrategy == nil || cfg.UpdateStrategy.Type != workv1.UpdateStrategyTypeReadOnly {
				t.Error("copied annotation unlocked restored work")
			}
		}
		foundReject := false
		for len(recorder.Events) > 0 {
			if ev := <-recorder.Events; ev != "" && containsSubstr(ev, "MigrationWindowRejected") {
				foundReject = true
			}
		}
		if !foundReject {
			t.Error("expected MigrationWindowRejected event on mismatched restore request")
		}
	})

	t.Run("expired active window closes and emits MigrationWindowExpired", func(t *testing.T) {
		rejectedMigrationWindows.reset()
		cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
			Name: "test", Finalizers: []string{constants.ManifestWorkFinalizer},
			Annotations: map[string]string{
				"import.open-cluster-management.io/disable-auto-import":           "",
				"global-hub.open-cluster-management.io/allow-manifestwork-update": "true",
			},
		}}
		work := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
			Name: "test-klusterlet", Namespace: "test", UID: types.UID("work-exp"), Generation: 1,
			Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
		}}
		work.Spec.Workload.Manifests = makeMigrationWorkPayload(
			`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"dGFyZ2V0"}}`,
			`{"apiVersion":"operator.open-cluster-management.io/v1","kind":"Klusterlet","metadata":{"name":"klusterlet"},"spec":{"registrationConfiguration":{"featureGates":[{"feature":"MultipleHubs","mode":"Enable"}],"bootstrapKubeConfigs":{"type":"LocalSecrets","localSecretsConfig":{"kubeConfigSecrets":[{"name":"bootstrap-target"}]}}}}}`,
		)
		expiredReq := makeMigrationRequestJSON(t, work, time.Now().Add(-time.Minute))
		cluster.Annotations["global-hub.open-cluster-management.io/migration-work-request"] = expiredReq
		work.Annotations = map[string]string{"global-hub.open-cluster-management.io/migration-work-active": expiredReq}

		kube := kubefake.NewSimpleClientset()
		secrets := informers.NewSharedInformerFactory(kube, 0)
		works := workfake.NewSimpleClientset(work)
		factory := workinformers.NewSharedInformerFactory(works, 0)
		informer := factory.Work().V1().ManifestWorks()
		if err := informer.Informer().GetStore().Add(work.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		recorder := events.NewFakeRecorder(10)
		r := NewReconcileManifestWork(
			&helpers.ClientHolder{RuntimeClient: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(cluster).Build(),
				OperatorClient: operatorfake.NewSimpleClientset(), KubeClient: kube, WorkClient: works},
			&source.InformerHolder{ImportSecretLister: secrets.Core().V1().Secrets().Lister(), KlusterletWorkLister: informer.Lister()},
			testscheme, eventstesting.NewTestingEventRecorder(t), recorder,
		)
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
			t.Fatal(err)
		}
		got, err := works.WorkV1().ManifestWorks("test").Get(ctx, "test-klusterlet", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Annotations["global-hub.open-cluster-management.io/migration-work-active"] != "" {
			t.Error("expired window remained active")
		}
		if got.Annotations["global-hub.open-cluster-management.io/migration-work-closed"] != expiredReq {
			t.Error("expired window did not record closure")
		}
		foundExpired := false
		for len(recorder.Events) > 0 {
			if ev := <-recorder.Events; containsSubstr(ev, "MigrationWindowExpired") {
				foundExpired = true
			}
		}
		if !foundExpired {
			t.Error("expected MigrationWindowExpired event")
		}
		// Steady-state reconcile after expiry must not spam MigrationWindowRejected.
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
			t.Fatal(err)
		}
		if len(recorder.Events) > 0 {
			t.Errorf("unexpected duplicate event on steady-state reconcile after expiry: %q", <-recorder.Events)
		}
	})

	t.Run("preserves unrelated ManifestConfigs and FeedbackRules across open and close", func(t *testing.T) {
		rejectedMigrationWindows.reset()
		cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
			Name: "test", Finalizers: []string{constants.ManifestWorkFinalizer},
			Annotations: map[string]string{
				"import.open-cluster-management.io/disable-auto-import":           "",
				"global-hub.open-cluster-management.io/allow-manifestwork-update": "true",
			},
		}}
		work := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
			Name: "test-klusterlet", Namespace: "test", UID: types.UID("work-preserve"), Generation: 1,
			Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
		}}
		work.Spec.Workload.Manifests = makeMigrationWorkPayload(
			`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"dGFyZ2V0"}}`,
			`{"apiVersion":"operator.open-cluster-management.io/v1","kind":"Klusterlet","metadata":{"name":"klusterlet"},"spec":{"registrationConfiguration":{"featureGates":[{"feature":"MultipleHubs","mode":"Enable"}],"bootstrapKubeConfigs":{"type":"LocalSecrets","localSecretsConfig":{"kubeConfigSecrets":[{"name":"bootstrap-target"}]}}}}}`,
		)
		work.Spec.ManifestConfigs = []workv1.ManifestConfigOption{
			{
				ResourceIdentifier: workv1.ResourceIdentifier{Group: "operator.open-cluster-management.io", Resource: "klusterlets", Name: "klusterlet"},
				FeedbackRules:      []workv1.FeedbackRule{{Type: workv1.WellKnownStatusType}},
				UpdateStrategy:     &workv1.UpdateStrategy{Type: workv1.UpdateStrategyTypeReadOnly},
			},
			{
				ResourceIdentifier: workv1.ResourceIdentifier{Group: "", Resource: "configmaps", Namespace: "open-cluster-management-agent", Name: "extra-rule"},
				FeedbackRules:      []workv1.FeedbackRule{{Type: workv1.WellKnownStatusType}},
			},
		}
		req := makeMigrationRequestJSON(t, work, time.Now().Add(time.Minute))
		cluster.Annotations["global-hub.open-cluster-management.io/migration-work-request"] = req

		kube := kubefake.NewSimpleClientset()
		secrets := informers.NewSharedInformerFactory(kube, 0)
		works := workfake.NewSimpleClientset(work)
		factory := workinformers.NewSharedInformerFactory(works, 0)
		informer := factory.Work().V1().ManifestWorks()
		if err := informer.Informer().GetStore().Add(work.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		r := NewReconcileManifestWork(
			&helpers.ClientHolder{RuntimeClient: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(cluster).Build(),
				OperatorClient: operatorfake.NewSimpleClientset(), KubeClient: kube, WorkClient: works},
			&source.InformerHolder{ImportSecretLister: secrets.Core().V1().Secrets().Lister(), KlusterletWorkLister: informer.Lister()},
			testscheme, eventstesting.NewTestingEventRecorder(t), events.NewFakeRecorder(10),
		)
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
			t.Fatal(err)
		}
		opened, err := works.WorkV1().ManifestWorks("test").Get(ctx, "test-klusterlet", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		foundKlusterletFeedback, foundExtraRule := false, false
		for _, cfg := range opened.Spec.ManifestConfigs {
			if cfg.ResourceIdentifier.Resource == "klusterlets" && len(cfg.FeedbackRules) == 1 {
				foundKlusterletFeedback = true
			}
			if cfg.ResourceIdentifier.Name == "extra-rule" && len(cfg.FeedbackRules) == 1 {
				foundExtraRule = true
			}
		}
		if !foundKlusterletFeedback || !foundExtraRule {
			t.Errorf("unrelated ManifestConfigs/FeedbackRules were dropped on open: %+v", opened.Spec.ManifestConfigs)
		}

		// Close the window (remove opt-in while keeping request) and verify FeedbackRules,
		// extra-rule, and ReadOnly restoration on workload manifests all survive closure.
		delete(cluster.Annotations, "global-hub.open-cluster-management.io/allow-manifestwork-update")
		if err := r.clientHolder.RuntimeClient.Update(ctx, cluster); err != nil {
			t.Fatal(err)
		}
		_ = informer.Informer().GetStore().Update(opened.DeepCopy())
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
			t.Fatal(err)
		}
		closed, err := works.WorkV1().ManifestWorks("test").Get(ctx, "test-klusterlet", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if closed.Annotations["global-hub.open-cluster-management.io/migration-work-active"] != "" ||
			closed.Annotations["global-hub.open-cluster-management.io/migration-work-closed"] != req {
			t.Fatalf("expected closed marker %q and empty active marker, got annotations=%+v", req, closed.Annotations)
		}
		closedKlusterletFeedback, closedKlusterletRO, closedSecretRO, closedExtraRule := false, false, false, false
		for _, cfg := range closed.Spec.ManifestConfigs {
			ro := cfg.UpdateStrategy != nil && cfg.UpdateStrategy.Type == workv1.UpdateStrategyTypeReadOnly
			if cfg.ResourceIdentifier.Resource == "klusterlets" {
				closedKlusterletFeedback = len(cfg.FeedbackRules) == 1
				closedKlusterletRO = ro
			}
			if cfg.ResourceIdentifier.Resource == "secrets" && cfg.ResourceIdentifier.Name == "bootstrap-target" {
				closedSecretRO = ro
			}
			if cfg.ResourceIdentifier.Name == "extra-rule" && len(cfg.FeedbackRules) == 1 {
				closedExtraRule = true
			}
		}
		if !closedKlusterletFeedback || !closedExtraRule {
			t.Errorf("unrelated ManifestConfigs/FeedbackRules were dropped on close: %+v", closed.Spec.ManifestConfigs)
		}
		if !closedKlusterletRO || !closedSecretRO {
			t.Errorf("workload manifests were not restored to ReadOnly on close: %+v", closed.Spec.ManifestConfigs)
		}
	})

	t.Run("payload replacement closes open window", func(t *testing.T) {
		rejectedMigrationWindows.reset()
		cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
			Name: "test", Finalizers: []string{constants.ManifestWorkFinalizer},
			Annotations: map[string]string{
				"import.open-cluster-management.io/disable-auto-import":           "",
				"global-hub.open-cluster-management.io/allow-manifestwork-update": "true",
			},
		}}
		work := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
			Name: "test-klusterlet", Namespace: "test", UID: types.UID("work-rep"), Generation: 1,
			Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
		}}
		work.Spec.Workload.Manifests = makeMigrationWorkPayload(
			`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"dGFyZ2V0"}}`,
			`{"apiVersion":"operator.open-cluster-management.io/v1","kind":"Klusterlet","metadata":{"name":"klusterlet"},"spec":{"registrationConfiguration":{"featureGates":[{"feature":"MultipleHubs","mode":"Enable"}],"bootstrapKubeConfigs":{"type":"LocalSecrets","localSecretsConfig":{"kubeConfigSecrets":[{"name":"bootstrap-target"}]}}}}}`,
		)
		req := makeMigrationRequestJSON(t, work, time.Now().Add(time.Minute))
		cluster.Annotations["global-hub.open-cluster-management.io/migration-work-request"] = req
		work.Annotations = map[string]string{"global-hub.open-cluster-management.io/migration-work-active": req}
		// Replace payload so digest no longer matches.
		work.Spec.Workload.Manifests[0].Raw = []byte(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"b3RoZXI="}}`)

		kube := kubefake.NewSimpleClientset()
		secrets := informers.NewSharedInformerFactory(kube, 0)
		works := workfake.NewSimpleClientset(work)
		factory := workinformers.NewSharedInformerFactory(works, 0)
		informer := factory.Work().V1().ManifestWorks()
		if err := informer.Informer().GetStore().Add(work.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		r := NewReconcileManifestWork(
			&helpers.ClientHolder{RuntimeClient: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(cluster).Build(),
				OperatorClient: operatorfake.NewSimpleClientset(), KubeClient: kube, WorkClient: works},
			&source.InformerHolder{ImportSecretLister: secrets.Core().V1().Secrets().Lister(), KlusterletWorkLister: informer.Lister()},
			testscheme, eventstesting.NewTestingEventRecorder(t), events.NewFakeRecorder(10),
		)
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
			t.Fatal(err)
		}
		got, err := works.WorkV1().ManifestWorks("test").Get(ctx, "test-klusterlet", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Annotations["global-hub.open-cluster-management.io/migration-work-active"] != "" {
			t.Error("replaced payload did not close active window")
		}
		for _, cfg := range got.Spec.ManifestConfigs {
			if cfg.UpdateStrategy == nil || cfg.UpdateStrategy.Type != workv1.UpdateStrategyTypeReadOnly {
				t.Error("replaced payload left resource writable")
			}
		}
	})

	t.Run("rejects window exceeding max duration or far-future year without overflow", func(t *testing.T) {
		rejectedMigrationWindows.reset()
		cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
			Name: "test", Finalizers: []string{constants.ManifestWorkFinalizer},
			Annotations: map[string]string{
				"import.open-cluster-management.io/disable-auto-import":           "",
				"global-hub.open-cluster-management.io/allow-manifestwork-update": "true",
			},
		}}
		work := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
			Name: "test-klusterlet", Namespace: "test", UID: types.UID("work-max"), Generation: 1,
			Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
		}}
		work.Spec.Workload.Manifests = makeMigrationWorkPayload(
			`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"dGFyZ2V0"}}`,
			`{"apiVersion":"operator.open-cluster-management.io/v1","kind":"Klusterlet","metadata":{"name":"klusterlet"},"spec":{"registrationConfiguration":{"featureGates":[{"feature":"MultipleHubs","mode":"Enable"}],"bootstrapKubeConfigs":{"type":"LocalSecrets","localSecretsConfig":{"kubeConfigSecrets":[{"name":"bootstrap-target"}]}}}}}`,
		)
		work.Spec.ManifestConfigs = buildManifestConfigs(cluster, work.Spec.Workload.Manifests)
		cluster.Annotations["global-hub.open-cluster-management.io/migration-work-request"] = makeMigrationRequestJSON(t, work, time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC))

		kube := kubefake.NewSimpleClientset()
		secrets := informers.NewSharedInformerFactory(kube, 0)
		works := workfake.NewSimpleClientset(work)
		factory := workinformers.NewSharedInformerFactory(works, 0)
		informer := factory.Work().V1().ManifestWorks()
		if err := informer.Informer().GetStore().Add(work.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		r := NewReconcileManifestWork(
			&helpers.ClientHolder{RuntimeClient: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(cluster).Build(),
				OperatorClient: operatorfake.NewSimpleClientset(), KubeClient: kube, WorkClient: works},
			&source.InformerHolder{ImportSecretLister: secrets.Core().V1().Secrets().Lister(), KlusterletWorkLister: informer.Lister()},
			testscheme, eventstesting.NewTestingEventRecorder(t), events.NewFakeRecorder(10),
		)
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}})
		if err != nil {
			t.Fatal(err)
		}
		if res.RequeueAfter != 0 {
			t.Errorf("far-future rejected request must not schedule requeue, got %s", res.RequeueAfter)
		}
		got, err := works.WorkV1().ManifestWorks("test").Get(ctx, "test-klusterlet", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Annotations["global-hub.open-cluster-management.io/migration-work-active"] != "" {
			t.Error("far-future request was accepted")
		}
	})

	t.Run("multi-work dedupe does not spam MigrationWindowRejected when sibling CRDs work exists", func(t *testing.T) {
		rejectedMigrationWindows.reset()
		cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
			Name: "test", Finalizers: []string{constants.ManifestWorkFinalizer},
			Annotations: map[string]string{
				"import.open-cluster-management.io/disable-auto-import":           "",
				"global-hub.open-cluster-management.io/allow-manifestwork-update": "true",
				"global-hub.open-cluster-management.io/migration-work-request":    `{"version":"v1","migrationID":"m1","workUID":"wrong-uid","payloadSHA256":"abc","bootstrapSecret":"bootstrap-target","expiresAt":"2099-01-01T00:00:00Z"}`,
			},
		}}
		klWork := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
			Name: "test-klusterlet", Namespace: "test", UID: types.UID("work-kl"), Generation: 1,
			Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
		}}
		klWork.Spec.Workload.Manifests = makeMigrationWorkPayload(
			`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"dGFyZ2V0"}}`,
		)
		klWork.Spec.ManifestConfigs = buildManifestConfigs(cluster, klWork.Spec.Workload.Manifests)
		crdWork := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
			Name: "test-klusterlet-crds", Namespace: "test", UID: types.UID("work-crd"), Generation: 1,
			Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
		}}
		crdWork.Spec.Workload.Manifests = makeMigrationWorkPayload(
			`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"klusterlets.operator.open-cluster-management.io"}}`,
		)
		crdWork.Spec.ManifestConfigs = buildManifestConfigs(cluster, crdWork.Spec.Workload.Manifests)

		kube := kubefake.NewSimpleClientset()
		secrets := informers.NewSharedInformerFactory(kube, 0)
		works := workfake.NewSimpleClientset(klWork, crdWork)
		factory := workinformers.NewSharedInformerFactory(works, 0)
		informer := factory.Work().V1().ManifestWorks()
		if err := informer.Informer().GetStore().Add(klWork.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		if err := informer.Informer().GetStore().Add(crdWork.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		recorder := events.NewFakeRecorder(10)
		r := NewReconcileManifestWork(
			&helpers.ClientHolder{RuntimeClient: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(cluster).Build(),
				OperatorClient: operatorfake.NewSimpleClientset(), KubeClient: kube, WorkClient: works},
			&source.InformerHolder{ImportSecretLister: secrets.Core().V1().Secrets().Lister(), KlusterletWorkLister: informer.Lister()},
			testscheme, eventstesting.NewTestingEventRecorder(t), recorder,
		)
		for i := 0; i < 3; i++ {
			if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
				t.Fatal(err)
			}
		}
		if len(recorder.Events) != 1 {
			t.Errorf("expected exactly 1 deduplicated MigrationWindowRejected event across 3 reconciles with sibling CRD work, got %d", len(recorder.Events))
		}
	})

	t.Run("malformed manifest fails closed and refuses to open window", func(t *testing.T) {
		rejectedMigrationWindows.reset()
		cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
			Name: "test", Finalizers: []string{constants.ManifestWorkFinalizer},
			Annotations: map[string]string{
				"import.open-cluster-management.io/disable-auto-import":           "",
				"global-hub.open-cluster-management.io/allow-manifestwork-update": "true",
			},
		}}
		work := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
			Name: "test-klusterlet", Namespace: "test", UID: types.UID("work-bad"), Generation: 1,
			Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
		}}
		work.Spec.Workload.Manifests = makeMigrationWorkPayload(
			`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"dGFyZ2V0"}}`,
			`{"apiVersion":"operator.open-cluster-management.io/v1","kind":"Klusterlet","metadata":{"name":"klusterlet"},"spec":{"registrationConfiguration":{"featureGates":[{"feature":"MultipleHubs","mode":"Enable"}],"bootstrapKubeConfigs":{"type":"LocalSecrets","localSecretsConfig":{"kubeConfigSecrets":[{"name":"bootstrap-target"}]}}}}}`,
			`{"apiVersion":"v1","kind":"","metadata":{"name":""}}`,
		)
		cluster.Annotations["global-hub.open-cluster-management.io/migration-work-request"] = makeMigrationRequestJSON(t, work, time.Now().Add(time.Minute))

		kube := kubefake.NewSimpleClientset()
		secrets := informers.NewSharedInformerFactory(kube, 0)
		works := workfake.NewSimpleClientset(work)
		factory := workinformers.NewSharedInformerFactory(works, 0)
		informer := factory.Work().V1().ManifestWorks()
		if err := informer.Informer().GetStore().Add(work.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		recorder := events.NewFakeRecorder(10)
		r := NewReconcileManifestWork(
			&helpers.ClientHolder{RuntimeClient: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(cluster).Build(),
				OperatorClient: operatorfake.NewSimpleClientset(), KubeClient: kube, WorkClient: works},
			&source.InformerHolder{ImportSecretLister: secrets.Core().V1().Secrets().Lister(), KlusterletWorkLister: informer.Lister()},
			testscheme, eventstesting.NewTestingEventRecorder(t), recorder,
		)
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
			t.Fatal(err)
		}
		got, err := works.WorkV1().ManifestWorks("test").Get(ctx, "test-klusterlet", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Annotations["global-hub.open-cluster-management.io/migration-work-active"] != "" {
			t.Error("malformed manifest opened migration window instead of failing closed")
		}
		select {
		case ev := <-recorder.Events:
			if !containsSubstr(ev, "MigrationWindowRejected") || !containsSubstr(ev, "malformed workload manifest") {
				t.Errorf("expected MigrationWindowRejected for malformed workload manifest, got %q", ev)
			}
		default:
			t.Error("expected MigrationWindowRejected event for malformed workload manifest")
		}
	})

	t.Run("explicit Update overrides preserved wildcard ReadOnly rule", func(t *testing.T) {
		rejectedMigrationWindows.reset()
		cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
			Name: "test", Finalizers: []string{constants.ManifestWorkFinalizer},
			Annotations: map[string]string{
				"import.open-cluster-management.io/disable-auto-import":           "",
				"global-hub.open-cluster-management.io/allow-manifestwork-update": "true",
			},
		}}
		work := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
			Name: "test-klusterlet", Namespace: "test", UID: types.UID("work-wildcard"), Generation: 1,
			Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
		}}
		work.Spec.Workload.Manifests = makeMigrationWorkPayload(
			`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"dGFyZ2V0"}}`,
			`{"apiVersion":"operator.open-cluster-management.io/v1","kind":"Klusterlet","metadata":{"name":"klusterlet"},"spec":{"registrationConfiguration":{"featureGates":[{"feature":"MultipleHubs","mode":"Enable"}],"bootstrapKubeConfigs":{"type":"LocalSecrets","localSecretsConfig":{"kubeConfigSecrets":[{"name":"bootstrap-target"}]}}}}}`,
		)
		// Preserved wildcard ReadOnly rule covering all Secrets in open-cluster-management-agent.
		work.Spec.ManifestConfigs = []workv1.ManifestConfigOption{
			{
				ResourceIdentifier: workv1.ResourceIdentifier{
					Group:     "",
					Resource:  "secrets",
					Namespace: "open-cluster-management-agent",
					Name:      "",
				},
				UpdateStrategy: &workv1.UpdateStrategy{Type: workv1.UpdateStrategyTypeReadOnly},
			},
		}
		cluster.Annotations["global-hub.open-cluster-management.io/migration-work-request"] = makeMigrationRequestJSON(t, work, time.Now().Add(time.Minute))

		kube := kubefake.NewSimpleClientset()
		secrets := informers.NewSharedInformerFactory(kube, 0)
		works := workfake.NewSimpleClientset(work)
		factory := workinformers.NewSharedInformerFactory(works, 0)
		informer := factory.Work().V1().ManifestWorks()
		if err := informer.Informer().GetStore().Add(work.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		r := NewReconcileManifestWork(
			&helpers.ClientHolder{RuntimeClient: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(cluster).Build(),
				OperatorClient: operatorfake.NewSimpleClientset(), KubeClient: kube, WorkClient: works},
			&source.InformerHolder{ImportSecretLister: secrets.Core().V1().Secrets().Lister(), KlusterletWorkLister: informer.Lister()},
			testscheme, eventstesting.NewTestingEventRecorder(t), helpers.NewManagedClusterEventRecorder(ctx, kube),
		)
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}}); err != nil {
			t.Fatal(err)
		}
		got, err := works.WorkV1().ManifestWorks("test").Get(ctx, "test-klusterlet", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		foundExplicitUpdate := false
		for _, cfg := range got.Spec.ManifestConfigs {
			if cfg.ResourceIdentifier.Resource == "secrets" && cfg.ResourceIdentifier.Name == "bootstrap-target" {
				if cfg.UpdateStrategy == nil || cfg.UpdateStrategy.Type != workv1.UpdateStrategyTypeUpdate {
					t.Fatalf("expected explicit Update strategy on target secret, got %+v", cfg.UpdateStrategy)
				}
				foundExplicitUpdate = true
			}
		}
		if !foundExplicitUpdate {
			t.Fatal("target bootstrap secret config missing from ManifestConfigs")
		}
	})

	t.Run("sibling CRD work update failure does not delay migration window closure", func(t *testing.T) {
		rejectedMigrationWindows.reset()
		cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
			Name: "test", Finalizers: []string{constants.ManifestWorkFinalizer},
			Annotations: map[string]string{
				"import.open-cluster-management.io/disable-auto-import":           "",
				"global-hub.open-cluster-management.io/allow-manifestwork-update": "true",
			},
		}}
		klWork := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
			Name: "test-klusterlet", Namespace: "test", UID: types.UID("work-kl-err"), Generation: 1,
			Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
		}}
		klWork.Spec.Workload.Manifests = makeMigrationWorkPayload(
			`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"bootstrap-target","namespace":"open-cluster-management-agent"},"data":{"kubeconfig":"dGFyZ2V0"}}`,
			`{"apiVersion":"operator.open-cluster-management.io/v1","kind":"Klusterlet","metadata":{"name":"klusterlet"},"spec":{"registrationConfiguration":{"featureGates":[{"feature":"MultipleHubs","mode":"Enable"}],"bootstrapKubeConfigs":{"type":"LocalSecrets","localSecretsConfig":{"kubeConfigSecrets":[{"name":"bootstrap-target"}]}}}}}`,
		)
		expiredReq := makeMigrationRequestJSON(t, klWork, time.Now().Add(-time.Minute))
		klWork.Annotations = map[string]string{
			"global-hub.open-cluster-management.io/migration-work-active": expiredReq,
		}
		cluster.Annotations["global-hub.open-cluster-management.io/migration-work-request"] = expiredReq

		crdWork := &workv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{
			Name: "test-klusterlet-crds", Namespace: "test", UID: types.UID("work-crd-err"), Generation: 1,
			Labels: map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue},
		}}
		crdWork.Spec.Workload.Manifests = makeMigrationWorkPayload(
			`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"klusterlets.operator.open-cluster-management.io"}}`,
		)

		kube := kubefake.NewSimpleClientset()
		secrets := informers.NewSharedInformerFactory(kube, 0)
		works := workfake.NewSimpleClientset(klWork, crdWork)
		works.PrependReactor("update", "manifestworks", func(action clienttesting.Action) (bool, runtime.Object, error) {
			upd, ok := action.(clienttesting.UpdateAction)
			if ok && upd.GetObject().(*workv1.ManifestWork).Name == "test-klusterlet-crds" {
				return true, nil, fmt.Errorf("injected CRD update failure")
			}
			return false, nil, nil
		})
		factory := workinformers.NewSharedInformerFactory(works, 0)
		informer := factory.Work().V1().ManifestWorks()
		if err := informer.Informer().GetStore().Add(crdWork.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		if err := informer.Informer().GetStore().Add(klWork.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		r := NewReconcileManifestWork(
			&helpers.ClientHolder{RuntimeClient: fake.NewClientBuilder().WithScheme(testscheme).WithObjects(cluster).Build(),
				OperatorClient: operatorfake.NewSimpleClientset(), KubeClient: kube, WorkClient: works},
			&source.InformerHolder{ImportSecretLister: secrets.Core().V1().Secrets().Lister(), KlusterletWorkLister: informer.Lister()},
			testscheme, eventstesting.NewTestingEventRecorder(t), helpers.NewManagedClusterEventRecorder(ctx, kube),
		)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: cluster.Name}})
		if err == nil || !containsSubstr(err.Error(), "injected CRD update failure") {
			t.Fatalf("expected injected CRD update error to be returned for retry, got %v", err)
		}
		got, err := works.WorkV1().ManifestWorks("test").Get(ctx, "test-klusterlet", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Annotations["global-hub.open-cluster-management.io/migration-work-active"] != "" {
			t.Error("expired migration window was not closed when sibling CRD work update failed")
		}
		if got.Annotations["global-hub.open-cluster-management.io/migration-work-closed"] != expiredReq {
			t.Error("expected migration-work-closed marker on expired klusterlet work despite sibling CRD failure")
		}
	})

}

func containsSubstr(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || func() bool {
		for i := 0; i <= len(s)-len(sub); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	}())
}
