package upgrade

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	helmchart "helm.sh/helm/v3/pkg/chart"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func Test_allowed(t *testing.T) {
	tests := []struct {
		name string // description of this test case
		// Named input parameters for target function.
		upgrades []crdUpgrade
		wantErr  bool
	}{
		{
			name: "pass when there are no version changes",
			upgrades: []crdUpgrade{
				{
					from: crdWith([]string{"v1alpha1", "v1beta1"}, []string{"v1alpha1", "v1beta1"}),
					to:   crdWith([]string{"v1alpha1", "v1beta1"}, nil),
				},
			},
			wantErr: false,
		},
		{
			name: "pass when only adding a new version",
			upgrades: []crdUpgrade{
				{
					from: crdWith([]string{"v1alpha1", "v1beta1"}, []string{"v1alpha1", "v1beta1"}),
					to:   crdWith([]string{"v1alpha1", "v1beta1", "v1"}, nil),
				},
			},
			wantErr: false,
		},
		{
			name: "pass when dropping a migrated version",
			upgrades: []crdUpgrade{
				{
					from: crdWith([]string{"v1alpha1", "v1beta1"}, []string{"v1beta1"}),
					to:   crdWith([]string{"v1beta1"}, nil),
				},
			},
			wantErr: false,
		},
		{
			name: "block when dropping a non-migrated version",
			upgrades: []crdUpgrade{
				{
					from: crdWith([]string{"v1alpha1", "v1beta1"}, []string{"v1alpha1", "v1beta1"}),
					to:   crdWith([]string{"v1beta1"}, nil),
				},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotErr := allowed(tt.upgrades)
			if tt.wantErr {
				require.Error(t, gotErr)
				return
			}
			require.NoError(t, gotErr)
		})
	}
}

func crdWith(versions, storedVersions []string) apiextensionsv1.CustomResourceDefinition {
	crd := apiextensionsv1.CustomResourceDefinition{
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Kind: "Foo",
			},
		},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{
			StoredVersions: storedVersions,
		},
	}
	for _, version := range versions {
		crd.Spec.Versions = append(crd.Spec.Versions, apiextensionsv1.CustomResourceDefinitionVersion{Name: version})
	}
	return crd
}

func Test_credentialsFromSecret(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	makeSecret := func(secretType corev1.SecretType, data map[string][]byte) corev1.Secret {
		return corev1.Secret{
			Name: "reg-secret", Namespace: "default",
			Type: secretType,
			Data: data,
		}
	}
	dockerConfigJSON := func(auth string) []byte {
		cfg := map[string]any{
			"auths": map[string]any{
				"registry.example.com": map[string]string{
					"auth": auth,
				},
			},
		}
		b, _ := json.Marshal(cfg)
		return b
	}

	tests := []struct {
		name     string
		secret   corev1.Secret
		host     string
		wantUser string
		wantPass string
		wantErr  bool
	}{
		{
			name:     "extract user and password from auth value",
			secret:   makeSecret(corev1.SecretTypeDockerConfigJson, map[string][]byte{corev1.DockerConfigJsonKey: dockerConfigJSON(base64.StdEncoding.EncodeToString([]byte("user:pass")))}),
			host:     "registry.example.com",
			wantUser: "user",
			wantPass: "pass",
		},
		{
			name:    "no auth value provided",
			secret:  makeSecret(corev1.SecretTypeDockerConfigJson, map[string][]byte{corev1.DockerConfigJsonKey: dockerConfigJSON("")}),
			host:    "registry.example.com",
			wantErr: true,
		},
		{
			name:    "wrong secret type",
			secret:  makeSecret(corev1.SecretTypeOpaque, map[string][]byte{corev1.DockerConfigJsonKey: dockerConfigJSON(base64.StdEncoding.EncodeToString([]byte("user:pass")))}),
			host:    "registry.example.com",
			wantErr: true,
		},
		{
			name:    "missing dockerconfigjson key (should never happen in a real cluster since we already checked the secret type)",
			secret:  makeSecret(corev1.SecretTypeDockerConfigJson, map[string][]byte{}),
			host:    "registry.example.com",
			wantErr: true,
		},
		{
			name:    "bad base64 in auth field",
			secret:  makeSecret(corev1.SecretTypeDockerConfigJson, map[string][]byte{corev1.DockerConfigJsonKey: dockerConfigJSON("invalid-base64")}),
			host:    "registry.example.com",
			wantErr: true,
		},
		{
			name:    "no credentials for host",
			secret:  makeSecret(corev1.SecretTypeDockerConfigJson, map[string][]byte{corev1.DockerConfigJsonKey: dockerConfigJSON(base64.StdEncoding.EncodeToString([]byte("user:pass")))}),
			host:    "other.registry.com",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotUser, gotPass, gotErr := credentialsFromSecret(tt.secret, tt.host)
			if tt.wantErr {
				require.Error(t, gotErr)
				return
			}
			require.NoError(t, gotErr)
			assert.Equal(t, tt.wantUser, gotUser)
			assert.Equal(t, tt.wantPass, gotPass)
		})
	}
}

func Test_crdsFromChart(t *testing.T) {
	crdYAML := `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: foos.example.com
spec:
  group: example.com
  names:
    kind: Foo
    plural: foos
  scope: Namespaced
  versions:
  - name: v1alpha1
    served: true
    storage: true`

	deploymentYAML := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: some-deploy`

	makeChart := func(templates map[string]string) *helmchart.Chart {
		chrt := &helmchart.Chart{
			Metadata: &helmchart.Metadata{Name: "test-chart", Version: "0.1.0"},
		}
		for name, content := range templates {
			chrt.Templates = append(chrt.Templates, &helmchart.File{
				Name: "templates/" + name,
				Data: []byte(content),
			})
		}
		return chrt
	}

	tests := []struct {
		name      string
		templates map[string]string
		wantLen   int
		wantErr   bool
	}{
		{
			name:      "single CRD",
			templates: map[string]string{"crd.yaml": crdYAML},
			wantLen:   1,
		},
		{
			name:      "CRD with leading separator",
			templates: map[string]string{"crd.yaml": "---\n" + crdYAML},
			wantLen:   1,
		},
		{
			name:      "multi-document with CRD and non-CRD",
			templates: map[string]string{"mixed.yaml": crdYAML + "\n---\n" + deploymentYAML},
			wantLen:   1,
		},
		{
			name:      "empty chart",
			templates: map[string]string{},
			wantLen:   0,
		},
		{
			name:      "non-CRD only",
			templates: map[string]string{"deploy.yaml": deploymentYAML},
			wantLen:   0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chrt := makeChart(tt.templates)
			gotCRDs, gotErr := crdsFromChart(chrt)
			if tt.wantErr {
				require.Error(t, gotErr)
				return
			}
			require.NoError(t, gotErr)
			assert.Len(t, gotCRDs, tt.wantLen)
		})
	}
}
