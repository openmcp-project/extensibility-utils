package upgrade

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	helmchart "helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	helmregistry "helm.sh/helm/v3/pkg/registry"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"oras.land/oras-go/v2/registry/remote/auth"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

type Result struct {
	Allowed bool
	Reason  string
	Message string
}

// Allowed checks whether upgrading the chart referenced by ociRepoKey to chartVersion is safe by comparing its CRDs against the respective live cluster CRDs.
// Upgrades are blocked if a CRD version is removed that is still tracked as a stored version.
//
// Result.Allowed False indicates a blocked upgrade that requires user interaction where a user can either
// migrate resources to pass the upgrade gate or set the obj.spec.Version back to match the currently deployed version.
// Result.Allowed True indicates a passed upgrade check where a caller can proceed with updating any
// managed resources to the requested version.
func Allowed(ctx context.Context, platformClient, controlPlaneClient client.Client, pullSecret types.NamespacedName, chartURL, chartVersion string) (Result, error) {
	l := log.FromContext(ctx)
	chart, err := pullChart(ctx, platformClient, pullSecret, chartURL, chartVersion)
	if err != nil {
		return Result{}, fmt.Errorf("pulling chart version %q: %w", chartVersion, err)
	}
	chartCRDs, err := crdsFromChart(chart)
	if err != nil {
		return Result{}, fmt.Errorf("extracting CRDs from chart: %w", err)
	}
	var upgradePairs []crdUpgrade
	for _, chartCRD := range chartCRDs {
		var liveCRD apiextensionsv1.CustomResourceDefinition
		if err := controlPlaneClient.Get(ctx, types.NamespacedName{Name: chartCRD.Name}, &liveCRD); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return Result{}, fmt.Errorf("fetching CRD %q: %w", chartCRD.Name, err)
			}
			l.Info("skipped new CRD added with chart upgrade", "crd", chartCRD.Name, "chart version", chartVersion)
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
func pullChart(ctx context.Context, cl client.Client, pullSecret types.NamespacedName, chartURL, chartVersion string) (*helmchart.Chart, error) {
	if chartVersion == "" {
		return nil, fmt.Errorf("chartVersion must not be empty")
	}
	host := strings.TrimPrefix(chartURL, "oci://")
	if idx := strings.Index(host, "/"); idx != -1 {
		host = host[:idx]
	}
	var opts []helmregistry.ClientOption
	if pullSecret != (types.NamespacedName{}) {
		username, password, err := credentialsFromSecret(ctx, cl, pullSecret, host)
		if err != nil {
			return nil, fmt.Errorf("extracting credentials from secret %q: %w", pullSecret, err)
		}
		opts = append(opts, helmregistry.ClientOptAuthorizer(auth.Client{
			Credential: auth.StaticCredential(host, auth.Credential{Username: username, Password: password}),
		}))
	}
	regClient, err := helmregistry.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("creating registry client: %w", err)
	}
	ref := strings.TrimPrefix(chartURL, "oci://") + ":" + chartVersion
	result, err := regClient.Pull(ref)
	if err != nil {
		return nil, fmt.Errorf("pulling %q: %w", ref, err)
	}
	chart, err := loader.LoadArchive(bytes.NewReader(result.Chart.Data))
	if err != nil {
		return nil, fmt.Errorf("loading chart archive: %w", err)
	}
	return chart, nil
}

// credentialsFromSecret extracts username and password from a kubernetes.io/dockerconfigjson secret for the given registry host.
func credentialsFromSecret(ctx context.Context, cl client.Client, key types.NamespacedName, host string) (string, string, error) {
	var secret corev1.Secret
	if err := cl.Get(ctx, key, &secret); err != nil {
		return "", "", fmt.Errorf("fetching secret: %w", err)
	}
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
			Username string `json:"username"`
			Password string `json:"password"`
			Auth     string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(configJSON, &dockerConfig); err != nil {
		return "", "", fmt.Errorf("parsing dockerconfigjson: %w", err)
	}
	entry, ok := dockerConfig.Auths[host]
	if !ok {
		return "", "", fmt.Errorf("no credentials found for registry %q in secret %q", host, key)
	}
	// default to user/pw if available
	if entry.Username != "" && entry.Password != "" {
		return entry.Username, entry.Password, nil
	}
	// fall back to base64-encoded "username:password" in the auth field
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
// chart.CRDObjects() cannot be relied upon because it only scans the crds/ directory,
// but some charts (e.g. the fluxcd community chart) manage their CRDs as regular
// templates under templates/ instead of placing them in crds/.
func crdsFromChart(chrt *helmchart.Chart) ([]apiextensionsv1.CustomResourceDefinition, error) {
	// note "upgrade-test" is just an in-memory release name that is not applied to any cluster
	values, err := chartutil.ToRenderValues(chrt, chrt.Values, chartutil.ReleaseOptions{Name: "upgrade-test"}, chartutil.DefaultCapabilities)
	if err != nil {
		return nil, fmt.Errorf("composing render values: %w", err)
	}
	rendered, err := engine.Render(chrt, values)
	if err != nil {
		return nil, fmt.Errorf("rendering chart templates: %w", err)
	}
	var crds []apiextensionsv1.CustomResourceDefinition
	for _, content := range rendered {
		// Split on "---" document separators; handle both leading and mid-stream separators.
		for _, doc := range strings.Split(strings.TrimPrefix(content, "---\n"), "\n---") {
			doc = strings.TrimSpace(doc)
			if doc == "" {
				continue
			}
			var typeMeta metav1.TypeMeta
			if err := yaml.Unmarshal([]byte(doc), &typeMeta); err != nil {
				continue
			}
			if typeMeta.Kind != "CustomResourceDefinition" {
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
