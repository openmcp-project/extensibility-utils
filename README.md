# Extensibility Utils

A Go utility library for simplifying flux based OpenControlPlane service-providers with cross-cluster object management and Flux integration.

## Features

- **Object Manager**: Reconcile and manage Kubernetes objects across one or more clusters
- **Flux Integration**: Deploy Helm charts through Flux HelmRelease and OCIRepository resources
- **Secret Management**: Copy and manage Kubernetes secrets across clusters
- **Token Refresh**: Keep ServiceAccount tokens for MCP access fresh in workload cluster Secrets
- **Lifecycle Tracking**: Monitor object status and readiness with configurable policies
- **Dependency Management**: Define and respect object dependencies during reconciliation

## Package Documentation

### `pkg/objectmanager`

Core package for managing Kubernetes objects across clusters.

**Key Types:**
- `Manager`: Main interface for managing object lifecycle (Apply, Delete)
- `Cluster`: Represents a Kubernetes cluster containing objects
- `Object`: Wraps a client.Object with reconciliation and status functions
- `Cleaner`: Removes managed objects not in a specified list

**Key Features:**
- Dependency-aware reconciliation
- Configurable deletion policies (delete or orphan)
- Status tracking (Ready, Progressing, Terminating, Unknown)
- Multiple cleaner support for cleanup operations

### `pkg/flux`

Provides helpers for deploying Helm charts through Flux.

**Key Functions:**
- `ManageHelmRelease()`: Function to register a HelmRelease with a OCIRepository source

### `pkg/secret`

Utilities for managing Kubernetes secrets across clusters.

**Key Functions:**
- `ManagePullSecret()`: Register an image-pull secret copy
- `NewCleaner()`: Create a cleaner for managed pull secrets
- `PrefixName()`: Prefix and validate secret names to Kubernetes limits

### `pkg/tokenrefresh`

Controller that keeps a ServiceAccount token from a ManagedControlPlane in a Secret on a workload cluster,
independent of the service provider's main reconcile loop. The Secret is created by the caller; the
controller only writes the `token`, `ca.crt` and `namespace` keys and the
`<service-provider>.services.open-control-plane.io/token-creation-time` and `.../token-expiration-time`
annotations. Tokens are refreshed at 80% of their actual validity (the API server may grant a shorter
token than requested). A Secret that has a token but no creation annotation (e.g. written by an older
provider version) is refreshed on the first reconcile.

The caller should mint the first token with `EnsureToken()` while creating the Secret and leave an
existing token untouched afterwards, so a pod mounting the Secret as a required volume never sees it empty.

**Key Types:**
- `Reconciler[T]`: Generic controller for the service provider API type `T`
- `Binding`: ServiceAccount on the MCP cluster and Secret on the workload cluster
- `BindingFunc`: Returns the `Binding` of an object, gets a context so it can read further objects (e.g. a provider config) to resolve it
- `ClusterResolver`: Read-only function returning the MCP and workload cluster of an object

**Key Functions:**
- `SetupWithManager()`: Register the controller with a manager
- `EnsureToken()`: Mint a token and write it plus annotations into a Secret in memory (for the initial token)
- `ExpirationAnnotation()` / `CreationAnnotation()`: Annotation keys the controller writes on the Secret

```go
r := &tokenrefresh.Reconciler[*v1alpha1.Velero]{
	Client:              mgr.GetClient(),
	ServiceProviderName: "velero",
	NewObject:           func() *v1alpha1.Velero { return &v1alpha1.Velero{} },
	Clusters:            resolveClusters, // ClusterResolver returning the MCP and workload *clusters.Cluster
	Binding:             tokenBinding,
}
err := r.SetupWithManager(mgr, "velero-token-refresh")
```

### `pkg/discovery`

Utilities to resolve OCM (Open Component Model) components and resources from `Discovery` objects on a release channel umbrella component.

#### Usage

**1. Create a resolver**

`NewResolver` takes a `Config` whose central field is the per-discovery `DiscoveryConfig` map. It configures how each `Discovery` object is laid out and how its components and resources are matched.

**2. Apply/Delete the Discovery objects**

`Apply` creates or updates the `Discovery` objects on the platform cluster and `Delete` removes them. Both return a `requeue` bool: `true` means the objects are not settled yet and reconciliation should run again. Resolve only works once the relevant `Discovery` is applied and ready.

**3. Resolve resources**

`AccessURL` returns the OCI access URL of a single resource from the components in a discovery. `ListComponentVersions` returns the matching components versions, sorted oldest first. It uses the same component matching as `AccessURL`.

`Credentials` returns a reference to the first `kubernetes.io/dockerconfigjson` secret listed in the base component's effective OCM config (looked up in each entry's namespace, falling back to the resolver's namespace). It returns `nil` when no such secret exists, and only returns an error if it never found one *and* at least one lookup failed along the way.

#### How matching works

Resolution happens in two stages: first a *component* is selected within the discovery, then a *resource* is selected within that component.

##### Component matching

By default components are matched by `version` alone. If the version is not enough to uniquely identify a single component from a Discovery, pass `WithComponentMatchLabelValue(value)` to `AccessURL` / `ListComponentVersions`. The `value` is then matched against a component label:

| Label key used | When |
| --- | --- |
| `<serviceProvider>.services.open-control-plane.io/component` | default |
| `DiscoveryConfig.ComponentMatchLabelKey` | when set for that discovery |

**Why the label match exists**

A discovery can contain a *group of components of the same type*, not just a single component in multiple versions. Using the default, the membership is decided by existence of the label `<serviceProvider>.services.open-control-plane.io/componentType: <discoveryID>`. Every component carrying that label value is pulled into the same discovery.

Grouping by type (rather than one discovery per component) lets a caller treat "all components of this type" as one addressable unit to list their versions and resolve against them with a single discovery id, without knowing up front how many component instances of this type exist or what they are individually named.

Crossplane providers are a good illustration. `provider-btp`, `provider-cloudfoundry` and `provider-kubernetes` are all of type "provider", so they all carry the same `componentType` value and land in one discovery. A caller can then ask that single discovery for providers without enumerating each one. The trade-off is that a discovery can hold several *distinct* components, which is why matching by versions alone would be ambiguous.

The component-match label is how you disambiguate. You give each component a second label, with default `<serviceProvider>.services.open-control-plane.io/component` or a custom key via `DiscoveryConfig.ComponentMatchLabelKey`, and pass the label value you want via `WithComponentMatchLabelValue(value)`. Resolution then narrows to the component whose label **and** version match.

This is only necessary when a discovery contains more than one instance of a type. If each type resolves to a single component, version alone is enough and you can omit `WithComponentMatchLabelValue` entirely.

##### Resource matching

The `resourceIdentifier` you pass to `AccessURL` (e.g. `"image"`, `"helmChart"`) is, by default, matched against each resource's **type**. To change what it matches against, add an entry under `DiscoveryConfig.ResourceConfig` keyed by that identifier. Each entry sets exactly one of the following:

| `ResourceConfig[identifier]` field | Resource is matched by |
| --- | --- |
| *(no entry)* | resource **type** equals the identifier |
| `name` | resource **name** equals this value |
| `resourceType` | resource **type** equals this value |
| `label` | resource has a label with this `key` and `value` |

The map key is the identifier you will pass to `AccessURL`. It is only a lookup handle to find the applicable config and is **not** itself compared against anything on the resource. The chosen field then decides what the resource is actually matched against. This lets a caller-facing identifier differ from how the resource is named or typed in the component.

Example 1: `DiscoveryConfig` to look up by a different resourceType or name:

```go
apiv1alpha1.DiscoveryConfig{
    ResourceConfig: map[string]apiv1alpha1.ResourceConfig{
        // AccessURL(ctx, discID, "image", version) matches the resource whose type == "ociImage"
        "image": {ResourceType: "ociImage"},

        // AccessURL(ctx, discID, "helmChart", version) matches the resource whose name == "my-helm-chart"
        "helmChart": {Name: "my-helm-chart"},
    },
}
```

- `AccessURL(ctx, discID, "image", version)` → first resource with `type == "ociImage"`.
- `AccessURL(ctx, discID, "helmChart", version)` → first resource with `name == "my-helm-chart"`.

Example 2: `DiscoveryConfig` to look up by label or the default:

```go
apiv1alpha1.DiscoveryConfig{
    ResourceConfig: map[string]apiv1alpha1.ResourceConfig{
        // AccessURL(ctx, discID, "image", version) matches the resource carrying the label open-control-plane.io/name=my-image
        "image": {Label: &apiv1alpha1.LabelConfig{Key: "open-control-plane.io/name", Value: "my-image"}},
    },
}
```
- `AccessURL(ctx, discID, "image", version)` → first resource with a label `open-control-plane.io/name` whose value is `my-image`.
- `AccessURL(ctx, discID, "helmChart", version)` → no entry for `"helmChart"`, so it falls back to matching `type == "helmChart"`.

Note that `name`, `resourceType`, and `label` are mutually exclusive per entry: the config is validated to carry exactly one of them, and an entry with a `label` missing its `key` or `value` is rejected.

## Support, Feedback, Contributing

This project is open to feature requests/suggestions, bug reports etc. via [GitHub issues](https://github.com/openmcp-project/repository-template/issues). Contribution and feedback are encouraged and always welcome. For more information about how to contribute, the project structure, as well as additional contribution information, see our [Contribution Guidelines](https://github.com/openmcp-project/.github/blob/main/CONTRIBUTING.md).

## Security / Disclosure

If you find any bug that may be a security problem, please follow our instructions at [in our security policy](https://github.com/openmcp-project/repository-template/security/policy) on how to report it. Please do not create GitHub issues for security-related doubts or problems.

## Code of Conduct

We as members, contributors, and leaders pledge to make participation in our community a harassment-free experience for everyone. By participating in this project, you agree to abide by its [Code of Conduct](https://github.com/openmcp-project/.github/blob/main/CODE_OF_CONDUCT.md) at all times.

## Licensing

Copyright OpenControlPlane contributors. Please see our [LICENSE](LICENSE) for copyright and license information. Detailed information including third-party components and their licensing/copyright information is available [via the REUSE tool](https://api.reuse.software/info/github.com/openmcp-project/repository-template).

---

<p align="center">
  <a href="https://apeirora.eu/content/projects/">
    <img alt="BMWK-EU funding logo" src="https://apeirora.eu/assets/img/BMWK-EU.png" width="300"/>
  </a>
</p>

<p align="center">
  OpenControlPlane is part of <a href="https://apeirora.eu/content/projects/">ApeiroRA</a>, an EU Important Project of Common European Interest (IPCEI-CIS).
</p>

<p align="center">
  Copyright Linux Foundation Europe. For web site terms of use, trademark policy and other project policies please see <a href="https://linuxfoundation.eu/en/policies">https://linuxfoundation.eu/en/policies</a>.
</p>
