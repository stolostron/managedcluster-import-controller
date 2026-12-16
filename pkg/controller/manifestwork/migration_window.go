// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package manifestwork

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	workv1 "open-cluster-management.io/api/work/v1"
)

// Internal Global Hub-only flags for the scoped migration update-window protocol.
// These annotations are strictly reserved for Multicluster Global Hub managed
// cluster migration and must not be used by any other controller, DR workflow,
// or external caller.
const (
	migrationWindowOptIn      = "global-hub.open-cluster-management.io/allow-manifestwork-update"
	migrationWindowOptInTrue  = "true"
	migrationWindowRequest    = "global-hub.open-cluster-management.io/migration-work-request"
	klusterletAgentNamespace  = "open-cluster-management-agent"
	manifestResourceSecrets   = "secrets"
	manifestResourceKlusterlt = "klusterlets"

	// Upper bound on any single migration update window so a malformed or far-future
	// expiresAt cannot leave resources writable indefinitely or overflow time.Duration.
	maxMigrationWindowDuration = 30 * time.Minute
)

type migrationWorkRequest struct {
	Version         string      `json:"version"`
	MigrationID     string      `json:"migrationID"`
	WorkUID         string      `json:"workUID"`
	PayloadSHA256   string      `json:"payloadSHA256"`
	BootstrapSecret string      `json:"bootstrapSecret"`
	ExpiresAt       metav1.Time `json:"expiresAt"`
}

// buildMigrationLockedConfigs constructs ReadOnly ManifestConfigOptions for every
// manifest in the work using unstructured decoding, so kinds outside genericScheme
// (for example config.openshift.io/v1 Proxy) are still protected without panicking.
// Existing ManifestConfigOptions (such as FeedbackRules or non-workload entries)
// are preserved rather than discarded.
// Returns a non-nil error if any manifest is malformed or lacks Kind/Name so the
// caller fails closed rather than leaving an unprotected manifest writable, while
// still returning best-effort ReadOnly configs for all decodable manifests and
// preserved existing entries.
func buildMigrationLockedConfigs(
	manifests []workv1.Manifest, existing []workv1.ManifestConfigOption,
) ([]workv1.ManifestConfigOption, error) {
	existingByID := make(map[workv1.ResourceIdentifier]workv1.ManifestConfigOption, len(existing))
	for i := range existing {
		existingByID[existing[i].ResourceIdentifier] = *existing[i].DeepCopy()
	}

	seen := make(map[workv1.ResourceIdentifier]struct{}, len(manifests))
	configs := make([]workv1.ManifestConfigOption, 0, len(manifests)+len(existing))
	var firstErr error
	recordErr := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	for i, manifest := range manifests {
		if len(manifest.Raw) == 0 {
			recordErr(fmt.Errorf("manifest %d is empty", i))
			continue
		}
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(manifest.Raw, &obj.Object); err != nil {
			recordErr(fmt.Errorf("decode manifest %d: %w", i, err))
			continue
		}
		gvk := obj.GroupVersionKind()
		name := obj.GetName()
		if gvk.Kind == "" || name == "" {
			recordErr(fmt.Errorf("manifest %d missing kind or metadata.name", i))
			continue
		}
		plural, _ := meta.UnsafeGuessKindToResource(gvk)
		id := workv1.ResourceIdentifier{
			Group:     gvk.Group,
			Resource:  plural.Resource,
			Name:      name,
			Namespace: obj.GetNamespace(),
		}
		seen[id] = struct{}{}
		cfg, ok := existingByID[id]
		if !ok {
			cfg = workv1.ManifestConfigOption{ResourceIdentifier: id}
		}
		cfg.UpdateStrategy = &workv1.UpdateStrategy{
			Type: workv1.UpdateStrategyTypeReadOnly,
		}
		configs = append(configs, cfg)
	}

	// Preserve any existing ManifestConfigOptions not generated from the workload manifests.
	for i := range existing {
		if _, ok := seen[existing[i].ResourceIdentifier]; ok {
			continue
		}
		configs = append(configs, *existing[i].DeepCopy())
	}
	return configs, firstErr
}

type migrationWindowEvaluation struct {
	desired      []workv1.ManifestConfigOption
	active       bool
	expired      bool
	expiresAt    time.Time
	rejectReason string
}

// evaluateMigrationWindow is called only for existing works under disable-auto-import.
// It never changes creation or default import behavior. Rejected or expired requests
// retain the supplied ReadOnly configuration.
func evaluateMigrationWindow(cluster *clusterv1.ManagedCluster, work *workv1.ManifestWork,
	locked []workv1.ManifestConfigOption, now time.Time,
) migrationWindowEvaluation {
	reject := func(reason string) migrationWindowEvaluation {
		return migrationWindowEvaluation{desired: locked, rejectReason: reason}
	}
	if work.Name != cluster.Name+"-klusterlet" || work.Namespace != cluster.Name || work.UID == "" || !work.DeletionTimestamp.IsZero() {
		return reject("work is not an active existing klusterlet ManifestWork")
	}
	optIn, hasOptIn := cluster.Annotations[migrationWindowOptIn]
	rawRequest := cluster.Annotations[migrationWindowRequest]
	if !hasOptIn {
		// Opt-in removed (normal closure) — not a rejection.
		return migrationWindowEvaluation{desired: locked}
	}
	if optIn != migrationWindowOptInTrue {
		return reject("allow-manifestwork-update must be exactly \"true\"")
	}
	if rawRequest == "" {
		return reject("missing migration-work-request annotation")
	}
	var request migrationWorkRequest
	if err := json.Unmarshal([]byte(rawRequest), &request); err != nil {
		return reject("malformed migration-work-request JSON")
	}
	if request.Version != "v1" {
		return reject("unsupported migration request version")
	}
	if request.MigrationID == "" || request.BootstrapSecret == "" {
		return reject("missing migrationID or bootstrapSecret")
	}
	if request.WorkUID != string(work.UID) {
		return reject("workUID does not match existing ManifestWork")
	}
	if !now.Before(request.ExpiresAt.Time) {
		return migrationWindowEvaluation{desired: locked, expired: true, rejectReason: "migration window request expired"}
	}
	if request.ExpiresAt.After(now.Add(maxMigrationWindowDuration)) {
		return reject("migration window expiresAt exceeds maximum allowed duration")
	}
	payload, err := json.Marshal(work.Spec.Workload)
	if err != nil || request.PayloadSHA256 != fmt.Sprintf("%x", sha256.Sum256(payload)) {
		return reject("payloadSHA256 does not match current ManifestWork workload")
	}
	// Require the intended Secret and registration configuration in the same payload.
	secretFound, klusterletFound := false, false
	klusterletName := ""
	for _, manifest := range work.Spec.Workload.Manifests {
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(manifest.Raw, &obj.Object); err != nil {
			return reject("failed to decode workload manifest")
		}
		if obj.GetAPIVersion() == "v1" && obj.GetKind() == "Secret" && obj.GetNamespace() == klusterletAgentNamespace && obj.GetName() == request.BootstrapSecret {
			data, _, err := unstructured.NestedString(obj.Object, "data", "kubeconfig")
			if err != nil || data == "" || secretFound {
				return reject("invalid or duplicate bootstrap Secret manifest")
			}
			secretFound = true
		}
		if obj.GetAPIVersion() != "operator.open-cluster-management.io/v1" || obj.GetKind() != "Klusterlet" {
			continue
		}
		if klusterletFound || obj.GetName() == "" || obj.GetNamespace() != "" {
			return reject("invalid or duplicate Klusterlet manifest")
		}
		config, _, err := unstructured.NestedMap(obj.Object, "spec", "registrationConfiguration")
		if err != nil {
			return reject("failed to read Klusterlet registrationConfiguration")
		}
		typ, _, err := unstructured.NestedString(config, "bootstrapKubeConfigs", "type")
		if err != nil || typ != "LocalSecrets" {
			return reject("Klusterlet bootstrapKubeConfigs type must be LocalSecrets")
		}
		gates, _, err := unstructured.NestedSlice(config, "featureGates")
		if err != nil {
			return reject("failed to read Klusterlet featureGates")
		}
		enabled := false
		for _, gate := range gates {
			value, ok := gate.(map[string]interface{})
			if ok && value["feature"] == "MultipleHubs" && value["mode"] == "Enable" {
				enabled = true
			}
		}
		refs, _, err := unstructured.NestedSlice(config, "bootstrapKubeConfigs", "localSecretsConfig", "kubeConfigSecrets")
		if err != nil {
			return reject("failed to read Klusterlet kubeConfigSecrets")
		}
		referenced := false
		for _, ref := range refs {
			value, ok := ref.(map[string]interface{})
			if ok && value["name"] == request.BootstrapSecret {
				referenced = true
			}
		}
		if !enabled || !referenced {
			return reject("Klusterlet missing MultipleHubs feature gate or bootstrap Secret reference")
		}
		klusterletFound, klusterletName = true, obj.GetName()
	}
	if !secretFound || !klusterletFound {
		return reject("workload missing target bootstrap Secret or Klusterlet")
	}
	// Copy the options; never mutate informer-owned slices. Leave every unrelated
	// identifier and configuration unchanged rather than clearing the entire list.
	desired := make([]workv1.ManifestConfigOption, len(locked))
	for i := range locked {
		locked[i].DeepCopyInto(&desired[i])
		id := desired[i].ResourceIdentifier
		targetSecret := id.Group == "" && id.Resource == manifestResourceSecrets && id.Namespace == klusterletAgentNamespace && id.Name == request.BootstrapSecret
		targetKlusterlet := id.Group == "operator.open-cluster-management.io" && id.Resource == manifestResourceKlusterlt && id.Namespace == "" && id.Name == klusterletName
		if targetSecret || targetKlusterlet {
			desired[i].UpdateStrategy = &workv1.UpdateStrategy{
				Type: workv1.UpdateStrategyTypeUpdate,
			}
		}
	}
	return migrationWindowEvaluation{desired: desired, active: true, expiresAt: request.ExpiresAt.Time}
}
