// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package helpers

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	operatorv1 "open-cluster-management.io/api/operator/v1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/stolostron/managedcluster-import-controller/pkg/constants"
	"github.com/stolostron/managedcluster-import-controller/pkg/source"
)

// DeleteAutoImportSecret delete the auto-import-secret if the secret does not have the keeping annotation
func DeleteAutoImportSecret(ctx context.Context, kubeClient kubernetes.Interface,
	secret *corev1.Secret, recorder events.Recorder) error {
	if _, ok := secret.Annotations[constants.AnnotationKeepingAutoImportSecret]; ok {
		recorder.Eventf("AutoImportSecretSaved",
			"The auto import secret %s/%s is saved", secret.Namespace, secret.Name)
		return nil
	}

	if err := kubeClient.CoreV1().Secrets(secret.Namespace).Delete(
		ctx, secret.Name, metav1.DeleteOptions{}); err != nil {
		return err
	}

	recorder.Eventf("AutoImportSecretDeleted",
		"The auto import secret %s/%s is deleted", secret.Namespace, secret.Name)
	return nil
}

func NewManagedClusterImportSucceededCondition(s metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{
		Type:    constants.ConditionManagedClusterImportSucceeded,
		Status:  s,
		Reason:  reason,
		Message: message,
	}
}

func ContainAuthError(err error) bool {
	if errors.IsUnauthorized(err) || errors.IsForbidden(err) {
		return true
	}
	if errs, ok := err.(utilerrors.Aggregate); ok {
		for _, e := range errs.Errors() {
			if errors.IsUnauthorized(e) || errors.IsForbidden(e) {
				return true
			}
		}
	}
	return false
}

func ContainInternalServerError(err error) bool {
	// There should not be a NotFound error, because when applying for a resource,
	// the existence of the resource has been checked before all create requests
	if errors.IsAlreadyExists(err) || errors.IsConflict(err) ||
		errors.IsInternalError(err) || errors.IsTooManyRequests(err) {
		return true
	}
	if errs, ok := err.(utilerrors.Aggregate); ok {
		for _, e := range errs.Errors() {
			if errors.IsAlreadyExists(e) || errors.IsConflict(e) ||
				errors.IsInternalError(e) || errors.IsTooManyRequests(e) {
				return true
			}
		}
	}
	return false
}

// GenerateClientHolderFunc is a function to generate the managed cluster client holder which is
// used to import cluster(apply resources to the managed cluster)
type GenerateClientHolderFunc func(secret *corev1.Secret) (reconcile.Result, *ClientHolder, meta.RESTMapper, error)

// ImportHelper is used to helper controller to import managed cluster
type ImportHelper struct {
	informerHolder *source.InformerHolder
	recorder       events.Recorder
	log            logr.Logger

	generateClientHolderFunc GenerateClientHolderFunc
}

func (i *ImportHelper) WithGenerateClientHolderFunc(f GenerateClientHolderFunc) *ImportHelper {
	i.generateClientHolderFunc = f
	return i
}

func NewImportHelper(informerHolder *source.InformerHolder,
	recorder events.Recorder,
	log logr.Logger) *ImportHelper {
	return &ImportHelper{
		informerHolder: informerHolder,
		log:            log,
		recorder:       recorder,
	}
}

// klusterletFromImportSecret returns the Klusterlet object rendered into the import
// secret's import.yaml, or nil if this install mode does not render one (e.g. NoOperator).
func klusterletFromImportSecret(importSecret *corev1.Secret) *operatorv1.Klusterlet {
	for _, yaml := range SplitYamls(importSecret.Data[constants.ImportSecretImportYamlKey]) {
		if obj := MustCreateObject(yaml); obj != nil {
			if klusterlet, ok := obj.(*operatorv1.Klusterlet); ok {
				return klusterlet
			}
		}
	}
	return nil
}

// ensureTargetClusterNotAlreadyImported checks whether the specific klusterlet this
// import will create or update on the target cluster is already bound to a different
// managed cluster name. It only looks up that one klusterlet (by the name this import
// resolves to), not every klusterlet on the cluster: a single physical cluster can
// legitimately run several klusterlets at once -- e.g. a hosting cluster runs one
// hosted-mode klusterlet per cluster it hosts, and a cluster registered to several hubs
// runs one klusterlet per hub -- and those are unrelated to this import.
//
// It returns a non-empty conflict message if the klusterlet is already bound elsewhere.
// A non-nil error return means the check itself could not be completed (e.g. an RBAC or
// connectivity problem reaching the target cluster), which the caller should treat like
// any other apply failure rather than as a confirmed conflict.
func ensureTargetClusterNotAlreadyImported(clientHolder *ClientHolder, required *operatorv1.Klusterlet) (string, error) {
	if required == nil {
		// this install mode does not deploy a klusterlet, nothing to check
		return "", nil
	}

	existing, err := clientHolder.OperatorClient.OperatorV1().Klusterlets().Get(
		context.TODO(), required.Name, metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
			// the klusterlet does not exist on the target cluster yet
			return "", nil
		}
		return "", err
	}

	if existing.Spec.ClusterName != "" && existing.Spec.ClusterName != required.Spec.ClusterName {
		return fmt.Sprintf(
			"klusterlet %q on the target cluster is already bound to managed cluster %q; refusing to "+
				"rebind it to %q, detach %q first if this cluster should be renamed",
			required.Name, existing.Spec.ClusterName, required.Spec.ClusterName, existing.Spec.ClusterName), nil
	}
	return "", nil
}

func applyResourcesFunc(backupRestore bool, client *ClientHolder,
	restMapper meta.RESTMapper, recorder events.Recorder, importSecret *corev1.Secret) (bool, error) {
	if backupRestore {
		// only update the bootstrap secret on the managed cluster with the auto-import-secret
		return UpdateManagedClusterBootstrapSecret(client, importSecret, recorder)
	}
	return ImportManagedClusterFromSecret(client, restMapper, recorder, importSecret)
}

// Import uses the managedClusterKubeClientSecret to generate a managed cluster client,
// then use this client to import the managed cluster, return managed cluster import condition
// when finished apply.
func (i *ImportHelper) Import(backupRestore bool, cluster *clusterv1.ManagedCluster,
	managedClusterKubeClientSecret *corev1.Secret) (
	reconcile.Result, metav1.Condition, bool, error) {
	if i.generateClientHolderFunc == nil {
		// if generateClientHolderFunc is nil, panic here
		utilruntime.Must(fmt.Errorf("the generateClientHolderFunc in the ImportHelper is nil"))
	}

	clusterName := cluster.Name
	reqLogger := i.log.WithValues("Request.Name", clusterName)

	// move to importing state for the condition
	ic := meta.FindStatusCondition(cluster.Status.Conditions, constants.ConditionManagedClusterImportSucceeded)
	if ic == nil || ic.Reason == constants.ConditionReasonManagedClusterWaitForImporting {
		return reconcile.Result{Requeue: true},
			NewManagedClusterImportSucceededCondition(
				metav1.ConditionFalse,
				constants.ConditionReasonManagedClusterImporting,
				"Start to import managed cluster",
			), false, nil
	}

	// ensure the klusterlet manifest works exist
	workSelector := labels.SelectorFromSet(map[string]string{constants.KlusterletWorksLabel: constants.LabelValueTrue})
	manifestWorks, err := i.informerHolder.KlusterletWorkLister.ManifestWorks(clusterName).List(workSelector)
	if err != nil && !errors.IsNotFound(err) {
		return reconcile.Result{},
			NewManagedClusterImportSucceededCondition(
				metav1.ConditionFalse,
				constants.ConditionReasonManagedClusterImporting,
				fmt.Sprintf("Get klusterlet manifestwork failed: %v. Will retry", err),
			), false, err
	}
	// This check is to ensure when the hub is restored on another cluster, the klusterlet manifestworks are
	// created before calling the managed cluster to import. Otherwise, it is possible that klusterlet-agent
	// evicts the klusterlet manifestworks after it is imported to the new hub and klusterlet manifestworks
	// has not been created yet.
	// We do not need to check the specific number, since we do not know if there is crd manifestworks created.
	// It will not be created if installMode is noOperator.
	if errors.IsNotFound(err) || len(manifestWorks) == 0 {
		reqLogger.Info(fmt.Sprintf("Waiting for klusterlet manifest works for managed cluster %s", clusterName))
		return reconcile.Result{RequeueAfter: 3 * time.Second},
			NewManagedClusterImportSucceededCondition(
				metav1.ConditionFalse,
				constants.ConditionReasonManagedClusterImporting,
				"Expect klusterlet manifestworks created, but got none. Will retry",
			), false, nil
	}

	// build import client with managed cluster kube client secret
	result, clientHolder, restMapper, err := i.generateClientHolderFunc(managedClusterKubeClientSecret)
	if err != nil {
		return result,
			NewManagedClusterImportSucceededCondition(
				metav1.ConditionFalse,
				constants.ConditionReasonManagedClusterImportFailed,
				failureMessageOfInvalidAutoImportSecret(managedClusterKubeClientSecret, err),
			), false, err
	}

	importSecretName := fmt.Sprintf("%s-%s", clusterName, constants.ImportSecretNameSuffix)
	importSecret, err := i.informerHolder.ImportSecretLister.Secrets(clusterName).Get(importSecretName)
	if errors.IsNotFound(err) {
		return reconcile.Result{},
			NewManagedClusterImportSucceededCondition(
				metav1.ConditionFalse,
				constants.ConditionReasonManagedClusterImporting,
				"Wait for import secret",
			), false, nil
	}
	if err != nil {
		return reconcile.Result{},
			NewManagedClusterImportSucceededCondition(
				metav1.ConditionFalse,
				constants.ConditionReasonManagedClusterImportFailed,
				fmt.Sprintf("Get import secret failed: %v. Will retry", err),
			), false, err
	}

	// Refuse to import if the klusterlet this import targets is already running on the
	// target cluster and bound to a different managed cluster name. Without this check,
	// importing the same physical cluster a second time under a new name silently rebinds
	// the existing klusterlet (same cluster-scoped name, same bootstrap secret) and tears
	// down its running agent.
	//
	// This only applies on the path that actually applies a klusterlet. The backup/restore
	// path (applyResourcesFunc with backupRestore=true) only updates the bootstrap secret
	// and never touches the klusterlet, so it can be driven by a credential that is not
	// permitted to read klusterlets at all; running this check there would turn a missing
	// Klusterlets RBAC grant into a spurious import failure.
	if !backupRestore {
		conflictMsg, err := ensureTargetClusterNotAlreadyImported(clientHolder, klusterletFromImportSecret(importSecret))
		if err != nil {
			// the check itself could not be completed (RBAC/connectivity/etc), not a
			// confirmed conflict -- classify it the same way an apply failure would be
			condition := NewManagedClusterImportSucceededCondition(
				metav1.ConditionFalse,
				constants.ConditionReasonManagedClusterImportFailed,
				fmt.Sprintf("Failed to check for an existing klusterlet: %v", err),
			)
			if ContainAuthError(err) {
				condition.Message = failureMessageOfInvalidAutoImportSecretPrivileges(
					managedClusterKubeClientSecret, err)
			}
			if ContainInternalServerError(err) {
				condition.Reason = constants.ConditionReasonManagedClusterImporting
				condition.Message = fmt.Sprintf(
					"Checking for an existing klusterlet, error: %v. Will Retry", err)
			}
			return reconcile.Result{}, condition, false, err
		}
		if conflictMsg != "" {
			// this is a confirmed, terminal conflict, not a failed operation -- it will not
			// resolve by retrying on the usual error-backoff schedule, only by someone
			// detaching the existing registration. Record it on the condition and recheck
			// on a fixed interval instead of returning an error.
			return reconcile.Result{RequeueAfter: alreadyImportedRecheckPeriod},
				NewManagedClusterImportSucceededCondition(
					metav1.ConditionFalse,
					constants.ConditionReasonManagedClusterAlreadyImported,
					conflictMsg,
				), false, nil
		}
	}

	modified, err := applyResourcesFunc(backupRestore, clientHolder, restMapper, i.recorder, importSecret)
	if err != nil {
		condition := NewManagedClusterImportSucceededCondition(
			metav1.ConditionFalse,
			constants.ConditionReasonManagedClusterImportFailed,
			fmt.Sprintf("Try to import managed cluster, error: %v", err),
		)

		if ContainAuthError(err) {
			// return message reflects the auto import secret is invalid, so the user knows that
			// a correct secret needs to be re-provided
			condition.Message = failureMessageOfInvalidAutoImportSecretPrivileges(
				managedClusterKubeClientSecret, err)
		}

		if ContainInternalServerError(err) {
			// might be some internal server error, does not take up retry times
			condition.Reason = constants.ConditionReasonManagedClusterImporting
			condition.Message = fmt.Sprintf(
				"Try to import managed cluster, apply resources error: %v. Will Retry", err)
		}

		return reconcile.Result{}, condition, modified, err
	}

	return reconcile.Result{},
		NewManagedClusterImportSucceededCondition(
			metav1.ConditionFalse,
			constants.ConditionReasonManagedClusterImporting,
			conditionMessageImportingResourcesApplied,
		), modified, nil
}

func failureMessageOfKubeClientGerneration(managedClusterKubeClientSecret *corev1.Secret,
	err error) string {
	if managedClusterKubeClientSecret != nil {
		return fmt.Sprintf("Generate kube client by secret %s/%s, %v",
			managedClusterKubeClientSecret.Namespace, managedClusterKubeClientSecret.Name, err)
	}
	return fmt.Sprintf("Generate kube client error: %v", err)
}

func failureMessageOfInvalidAutoImportSecret(managedClusterKubeClientSecret *corev1.Secret,
	err error) string {
	if managedClusterKubeClientSecret != nil {
		return fmt.Sprintf("AutoImportSecretInvalid %s/%s; generate kube client by secret error: %v",
			managedClusterKubeClientSecret.Namespace, managedClusterKubeClientSecret.Name, err)
	}
	return fmt.Sprintf("Generate kube client error: %v", err)
}

func failureMessageOfInvalidAutoImportSecretPrivileges(managedClusterKubeClientSecret *corev1.Secret,
	err error) string {
	if managedClusterKubeClientSecret != nil {
		return fmt.Sprintf(
			"AutoImportSecretInvalid %s/%s; please check its permission, apply resources error: %v",
			managedClusterKubeClientSecret.Namespace, managedClusterKubeClientSecret.Name, err)
	}
	return fmt.Sprintf(
		"Apply resources error, please check kube client permission: %v", err)
}

const (
	conditionMessageImportingResourcesApplied = "Importing resources are applied, wait for resources be available"

	// alreadyImportedRecheckPeriod is how long to wait before rechecking a confirmed
	// ManagedClusterAlreadyImported conflict. The conflict cannot resolve itself -- it
	// needs the existing registration to be detached first -- so there is no point
	// retrying on the usual error-backoff schedule; we just periodically notice if the
	// cluster has since been detached and import can proceed.
	alreadyImportedRecheckPeriod = 5 * time.Minute
)

func ImportingResourcesApplied(condition *metav1.Condition) bool {
	if condition != nil && condition.Type == constants.ConditionManagedClusterImportSucceeded &&
		condition.Reason == constants.ConditionReasonManagedClusterImporting &&
		condition.Message == conditionMessageImportingResourcesApplied {
		return true
	}
	return false
}
