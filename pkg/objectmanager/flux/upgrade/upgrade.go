package upgrade

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	helmchart "helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	helmregistry "helm.sh/helm/v3/pkg/registry"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/types"
	"oras.land/oras-go/v2/registry/remote/auth"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

// Parameters of an upgrade check.
type Parameters struct {
	// ControlPlaneClient to fetch the live CRDs of a tenant for comparison.
	ControlPlaneClient client.Client
	// ChartURL defines the URL to pull from.
	ChartURL string
	// ChartURL defines the URL to pull from.
	ChartVersion string
	// PullSecret references an optional secret to pull the Helm chart.
	PullSecret *corev1.Secret
}

// Result of an upgrade check.
type Result struct {
	// Allowed False indicates a blocked upgrade that requires user interaction where a user can either
	// migrate resources to pass the upgrade gate or set the obj.spec.Version back to match the currently deployed version.
	// Result.Allowed True indicates a passed upgrade check where a caller can proceed with updating any
	// managed resources to the requested version.
	Allowed bool
	// Reason for status reporting.
	Reason string
	// Message for status reporting.
	Message string
}

// Allowed checks whether rolling out a Helm chart to chartVersion is safe by comparing its CRDs against the respective live cluster CRDs.
// Upgrades are blocked if a CRD version is removed that is still tracked as a stored version.
// Note:
// - Allowed only works with an OCI repository source for the Helm chart.
// - Allowed does not check for CRDs that are removed entirely by the new chart version — only version removals within CRDs
// - A nil error means the check completed successfully, not that the upgrade is permitted.
func Allowed(ctx context.Context, p Parameters) (Result, error) {
	l := log.FromContext(ctx)
	chart, err := pullChart(p.PullSecret, p.ChartURL, p.ChartVersion)
	if err != nil {
		return Result{}, fmt.Errorf("pulling chart version %q: %w", p.ChartVersion, err)
	}
	chartCRDs, err := crdsFromChart(chart)
	if err != nil {
		return Result{}, fmt.Errorf("extracting CRDs from chart: %w", err)
	}
	var upgradePairs []crdUpgrade
	for _, chartCRD := range chartCRDs {
		var liveCRD apiextensionsv1.CustomResourceDefinition
		if err := p.ControlPlaneClient.Get(ctx, types.NamespacedName{Name: chartCRD.Name}, &liveCRD); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return Result{}, fmt.Errorf("fetching CRD %q: %w", chartCRD.Name, err)
			}
			l.Info("skipped new CRD added with chart upgrade", "crd", chartCRD.Name, "chart version", p.ChartVersion)
			continue
		}
		upgradePairs = append(upgradePairs, crdUpgrade{from: liveCRD, to: chartCRD})
	}
	if err := allowed(upgradePairs); err != nil {
		return Result{
			Allowed: false,
			Reason:  "UpgradeBlocked",
			Message: err.Error(),
		}, nil
	}
	return Result{
		Allowed: true,
		Reason:  "UpgradePassed",
		Message: "No CRD version is dropped that is still tracked as stored version",
	}, nil
}

// pullChart pulls the helm chart at chartVersion directly from the OCI registry at chartURL.
func pullChart(pullSecret *corev1.Secret, chartURL, chartVersion string) (*helmchart.Chart, error) {
	if chartVersion == "" {
		return nil, fmt.Errorf("chartVersion must not be empty")
	}
	helmClient, err := helmClientWithCredentials(chartURL, pullSecret)
	if err != nil {
		return nil, fmt.Errorf("creating registry client: %w", err)
	}
	ref := strings.TrimPrefix(chartURL, "oci://") + ":" + chartVersion
	result, err := helmClient.Pull(ref)
	if err != nil {
		return nil, fmt.Errorf("pulling %q: %w", ref, err)
	}
	chart, err := loader.LoadArchive(bytes.NewReader(result.Chart.Data))
	if err != nil {
		return nil, fmt.Errorf("loading chart archive: %w", err)
	}
	return chart, nil
}

func extractHost(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("parsing URL %q: %w", rawURL, err)
	}
	if parsed.Scheme != "oci" {
		return "", fmt.Errorf("URL %q has unsupported scheme %q, expected oci://", rawURL, parsed.Scheme)
	}
	return parsed.Host, nil
}

func helmClientWithCredentials(chartURL string, pullSecret *corev1.Secret) (*helmregistry.Client, error) {
	host, err := extractHost(chartURL)
	if err != nil {
		return nil, err
	}
	var opts []helmregistry.ClientOption
	if pullSecret != nil {
		username, password, err := credentialsFromSecret(*pullSecret, host)
		if err != nil {
			return nil, fmt.Errorf("extracting credentials from secret %q: %w", client.ObjectKeyFromObject(pullSecret), err)
		}
		opts = append(opts, helmregistry.ClientOptAuthorizer(auth.Client{
			Credential: auth.StaticCredential(host, auth.Credential{Username: username, Password: password}),
		}))
	}
	return helmregistry.NewClient(opts...)
}

// credentialsFromSecret extracts username and password from a kubernetes.io/dockerconfigjson secret for the given registry host.
func credentialsFromSecret(secret corev1.Secret, host string) (string, string, error) {
	key := client.ObjectKeyFromObject(&secret)
	if secret.Type != corev1.SecretTypeDockerConfigJson {
		return "", "", fmt.Errorf("secret %q has type %q, expected %q", key, secret.Type, corev1.SecretTypeDockerConfigJson)
	}
	configJSON, ok := secret.Data[corev1.DockerConfigJsonKey]
	if !ok {
		return "", "", fmt.Errorf("secret %q missing %q key", key, corev1.DockerConfigJsonKey)
	}
	// see https://kubernetes.io/docs/concepts/configuration/secret/#docker-config-secrets for valid docker configuration json example
	var dockerConfig struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(configJSON, &dockerConfig); err != nil {
		return "", "", fmt.Errorf("parsing dockerconfigjson: %w", err)
	}
	entry, ok := dockerConfig.Auths[host]
	if !ok {
		return "", "", fmt.Errorf("no credentials found for registry %q in secret %q", host, key)
	}
	decoded, err := base64.StdEncoding.DecodeString(entry.Auth)
	if err != nil {
		return "", "", fmt.Errorf("decoding auth field for %q: %w", host, err)
	}
	parts := strings.SplitN(string(decoded), ":", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("unexpected auth format for %q in secret %q", host, key)
	}
	return parts[0], parts[1], nil
}

type crdUpgrade struct {
	from apiextensionsv1.CustomResourceDefinition
	to   apiextensionsv1.CustomResourceDefinition
}

// allowed returns an error if a CRD upgrade removes a version that is still tracked as a stored version.
func allowed(upgrades []crdUpgrade) error {
	for _, u := range upgrades {
		for _, fromVersion := range u.from.Spec.Versions {
			if !slices.ContainsFunc(u.to.Spec.Versions, func(v apiextensionsv1.CustomResourceDefinitionVersion) bool {
				return v.Name == fromVersion.Name
			}) && slices.Contains(u.from.Status.StoredVersions, fromVersion.Name) {
				return fmt.Errorf("removal of CRD %q version %q has been blocked. Migrate all existing %q resources on your control plane and remove %q from Status.StoredVersions of CRD %q", u.from.Spec.Names.Kind, fromVersion.Name, fromVersion.Name, fromVersion.Name, u.from.Spec.Names.Kind)
			}
		}
	}
	return nil
}

// crdsFromChart renders the chart templates and extracts all CRD manifests.
// Other than chart.CRDObjects() it does not rely on a chart placing its CRDs in the crds/ directory.
func crdsFromChart(chart *helmchart.Chart) ([]apiextensionsv1.CustomResourceDefinition, error) {
	// note "upgrade-test" is just an in-memory release name that is not applied to any cluster
	values, err := chartutil.ToRenderValues(chart, chart.Values, chartutil.ReleaseOptions{Name: "upgrade-test"}, chartutil.DefaultCapabilities)
	if err != nil {
		return nil, fmt.Errorf("composing render values: %w", err)
	}
	rendered, err := engine.Render(chart, values)
	if err != nil {
		return nil, fmt.Errorf("rendering chart templates: %w", err)
	}
	var crds []apiextensionsv1.CustomResourceDefinition
	for _, content := range rendered {
		for doc := range strings.SplitSeq(content, "\n---\n") {
			var meta struct {
				Kind string `json:"kind"`
			}
			if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
				return nil, fmt.Errorf("decoding YAML document: %w", err)
			}
			if meta.Kind != "CustomResourceDefinition" {
				continue
			}
			var crd apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal([]byte(doc), &crd); err != nil {
				return nil, fmt.Errorf("unmarshalling CRD: %w", err)
			}
			crds = append(crds, crd)
		}
	}
	return crds, nil
}
