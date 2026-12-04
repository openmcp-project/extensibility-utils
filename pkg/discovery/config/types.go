package config

import (
	ocmv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
)

// LabelConfig identifies an OCM label by its key and the exact value it must carry.
type LabelConfig struct {
	// Key is the name of the label to match.
	// +kubebuilder:validation:Required
	Key string `json:"key"`
	// Value is the value the label must have to be considered a match.
	// +kubebuilder:validation:Required
	Value string `json:"value"`
}

// ResourceConfig describes how to match a single resource within a discovered component.
// Exactly one of its fields may be set. The chosen field determines which attribute is used to identify the resource.
// +kubebuilder:validation:MinProperties=1
// +kubebuilder:validation:MaxProperties=1
type ResourceConfig struct {
	// Name matches the resource by its name.
	// +kubebuilder:validation:Optional
	Name string `json:"name,omitempty"`
	// ResourceType matches the resource by its type.
	// +kubebuilder:validation:Optional
	ResourceType string `json:"resourceType,omitempty"`
	// Label matches the resource by a label key/value pair.
	// +kubebuilder:validation:Optional
	Label *LabelConfig `json:"label,omitempty"`
}

// SelectorConfig overrides the default selectors used when creating a Discovery.
// When unset, a default component selector is derived from the service provider
// and discovery id.
type SelectorConfig struct {
	// ComponentSelector selects which OCM components the Discovery includes.
	// If not set the selector will default to match a label of the form
	// <serviceProvider>.services.open-control-plane.io/componentType: <discoveryID>
	// +kubebuilder:validation:Optional
	ComponentSelector *ocmv1alpha1.Selector `json:"componentSelector,omitempty"`
	// ResourceSelector selects which resources within those components the Discovery includes.
	// Unlike ComponentSelector, it has no default, meaning all resources are included.
	// +kubebuilder:validation:Optional
	ResourceSelector *ocmv1alpha1.Selector `json:"resourceSelector,omitempty"`
}

// DiscoveryConfig holds the configuration for a single Discovery keyed by its discovery ID.
// It controls how components and resources are selected and matched during resolution.
type DiscoveryConfig struct {
	// SelectorConfig overrides the selectors used when creating the Discovery.
	// They selector determine which components will be pulled into the Discovery.
	// +kubebuilder:validation:Optional
	SelectorConfig *SelectorConfig `json:"selectorConfig,omitempty"`
	// ComponentMatchLabelKey is the label key used to match a component by the value passed via WithComponentMatchLabelValue.
	// When empty, a default key of the form <serviceProvider>.services.open-control-plane.io/component is used.
	// +kubebuilder:validation:Optional
	ComponentMatchLabelKey string `json:"componentMatchLabelKey,omitempty"`
	// ResourceConfig maps a resource identifier to the rule used to match that resource.
	// When no entry exists for an identifier, the identifier is matched against the resource type by default.
	// +kubebuilder:validation:Optional
	ResourceConfig map[string]ResourceConfig `json:"resourceConfig,omitempty"`
}
