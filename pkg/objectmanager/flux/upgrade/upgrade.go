package upgrade

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	"github.com/fluxcd/pkg/runtime/conditions"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	helmchart "helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

const (
	upgradeGateConditionType     = "UpgradeAllowed"
	upgradeGateReasonPassed      = "Passed"
	upgradeGateReasonBlocked     = "Blocked"
	upgradeGateReasonInProgress  = "Checking"
	upgradeGateInProgressMessage = "CRDs are being analyzed for breaking version removals"
)

func conditionChecking(obj client.Object) *metav1.Condition {
	return &metav1.Condition{
		Type:               upgradeGateConditionType,
		Status:             metav1.ConditionUnknown,
		ObservedGeneration: obj.GetGeneration(),
		Reason:             upgradeGateReasonInProgress,
		Message:            upgradeGateInProgressMessage,
	}
}

// Allowed creates a temporary OCIRepository (derived from ociRepoName) for the given chartVersion
// and checks whether upgrading to it is safe by comparing its CRDs against the respective live
// cluster CRDs. Returns an UpgradeAllowed condition to track the upgrade allowed status and an error for technical errors.
// The caller is responsible preventing an upgrade by exiting reconciliation on UpgradeAllowed.Status False and requeuing on UpgradeAllowed.Status Unknonw.
//
// UpgradeAllowed.Status Unknown indicates that the upgrade check waits for required resources.
// UpgradeAllowed.Status False indicates a blocked upgrade that requires user interaction where a user can either migrate resources to pass the upgrade gate or set the obj.spec.Version back to match the obj.Status.Version.
// UpgradeAllowed.Status True indicates a passed upgrade check where a caller can proceed with updating any managed resources to the requested version.
//
// Upgrades are blocked if a CRD version is removed that is still tracked as a stored version.
func Allowed(ctx context.Context, obj client.Object, ociRepoClient client.Client, cpClient client.Client, ociRepoKey types.NamespacedName, chartVersion string) (*metav1.Condition, error) {
	l := log.FromContext(ctx)
	if err := sourcev1.AddToScheme(ociRepoClient.Scheme()); err != nil {
		return nil, err
	}
	var ociRepo sourcev1.OCIRepository
	if err := ociRepoClient.Get(ctx, ociRepoKey, &ociRepo); err != nil {
		return nil, fmt.Errorf("fetching OCIRepository %q: %w", ociRepoKey, err)
	}
	// create or update temp repo
	tempRepo := sourcev1.OCIRepository{}
	tempRepo.SetName(ociRepoKey.Name + "upgrade-test")
	tempRepo.SetNamespace(ociRepoKey.Namespace)
	res, err := controllerruntime.CreateOrUpdate(ctx, ociRepoClient, &tempRepo, func() error {
		tempRepo.Spec = ociRepo.Spec
		tempRepo.Spec.Reference = &sourcev1.OCIRepositoryRef{Tag: chartVersion}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("creating/updating temporary OCIRepository for version %q: %w", chartVersion, err)
	}
	if res != controllerutil.OperationResultNone {
		// wait for temp repo
		return conditionChecking(obj), nil
	}
	if err := ociRepoClient.Get(ctx, client.ObjectKeyFromObject(&tempRepo), &tempRepo); err != nil {
		return nil, fmt.Errorf("fetching temporary OCIRepository %q: %w", tempRepo.GetName(), err)
	}
	if !conditions.IsTrue(&tempRepo, fluxmeta.ReadyCondition) || tempRepo.Status.Artifact == nil {
		// wait for temp repo
		return conditionChecking(obj), nil
	}

	artifactURL := tempRepo.Status.Artifact.URL
	httpClient := http.DefaultClient
	resp, err := httpClient.Get(artifactURL)
	if err != nil {
		return nil, fmt.Errorf("downloading chart artifact from %q: %w", artifactURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading chart artifact from %q: unexpected status %s", artifactURL, resp.Status)
	}
	chart, err := loader.LoadArchive(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("loading helm chart archive: %w", err)
	}
	chartCRDs, err := crdsFromChart(chart)
	if err != nil {
		return nil, fmt.Errorf("extracting CRDs from chart: %w", err)
	}
	upgradePairs := []crdUpgrade{}
	for _, chartCRD := range chartCRDs {
		var liveCRD apiextensionsv1.CustomResourceDefinition
		if err := cpClient.Get(ctx, types.NamespacedName{Name: chartCRD.Name}, &liveCRD); err != nil {
			l.Info("skipped new CRD added with chart upgrade", "crd", chartCRD.Name, "chart version", chartVersion)
			continue
		}
		upgradePairs = append(upgradePairs, crdUpgrade{from: liveCRD, to: chartCRD})
	}
	if err := allowed(upgradePairs); err != nil {
		// upgrade blocked
		return &metav1.Condition{
			Type:               upgradeGateConditionType,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: obj.GetGeneration(),
			Reason:             upgradeGateReasonBlocked,
			Message:            err.Error(),
		}, nil
	}
	// check finished; delete temp repo
	if err := ociRepoClient.Delete(ctx, &tempRepo); err != nil {
		return nil, fmt.Errorf("deleting temporary OCIRepository %q: %w", tempRepo.GetName(), err)
	}
	// upgrade allowed
	return &metav1.Condition{
		Type:               upgradeGateConditionType,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: obj.GetGeneration(),
		Reason:             upgradeGateReasonPassed,
		Message:            "No CRD version is dropped that is still tracked as stored version",
	}, nil
}

type crdUpgrade struct {
	from apiextensionsv1.CustomResourceDefinition
	to   apiextensionsv1.CustomResourceDefinition
}

// allowed returns an error if a CRD upgrade removes a version that is still tracked as stored version
func allowed(upgrades []crdUpgrade) error {
	for _, u := range upgrades {
		// check for each from.Version if it has been removed from to.Versions
		for _, fromVersion := range u.from.Spec.Versions {
			if !slices.ContainsFunc(u.to.Spec.Versions, func(v apiextensionsv1.CustomResourceDefinitionVersion) bool {
				return v.Name == fromVersion.Name
				// if a fromVersion has been removed, we need to further investigate if the live CRD still tracks this version as a storedVersion
			}) && slices.Contains(u.from.Status.StoredVersions, fromVersion.Name) {
				return fmt.Errorf("removal of CRD %q version %q has been blocked. Migrate all existing %q resources on your control plane and remove %q from Status.StoredVersions of CRD %q", u.from.Spec.Names.Kind, fromVersion.Name, fromVersion.Name, fromVersion.Name, u.from.Spec.Names.Kind)
			}
		}
	}
	return nil
}

// crdsFromChart renders the chart templates and extracts all CRD manifests.
// chart.CRDObjects() cannot be relied upon because it only scans the crds/ directory,
// but some charts (e.g. the fluxcd community chart) manage their CRDs as regular
// templates under templates/ instead of placing them in crds/.
func crdsFromChart(chrt *helmchart.Chart) ([]apiextensionsv1.CustomResourceDefinition, error) {
	values, err := chartutil.ToRenderValues(chrt, chrt.Values, chartutil.ReleaseOptions{
		Name: "upgrade-test",
		// namespace should not be required
		// Namespace: "default",
	}, chartutil.DefaultCapabilities)
	if err != nil {
		return nil, fmt.Errorf("composing render values: %w", err)
	}
	rendered, err := engine.Render(chrt, values)
	if err != nil {
		return nil, fmt.Errorf("rendering chart templates: %w", err)
	}
	var crds []apiextensionsv1.CustomResourceDefinition
	for _, content := range rendered {
		for _, doc := range strings.Split(content, "\n---") {
			doc = strings.TrimSpace(doc)
			if doc == "" {
				continue
			}
			var crd apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal([]byte(doc), &crd); err != nil {
				continue
			}
			crds = append(crds, crd)
		}
	}
	return crds, nil
}
