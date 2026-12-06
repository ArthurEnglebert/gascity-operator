// Package v1alpha1 contains the API types of the Gas City operator.
//
// The group name and the version are placeholders chosen for a proposal to the
// maintainers of Gas City; see docs/design.md section 6.1.
//
// +kubebuilder:object:generate=true
// +groupName=gascity.com
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// GroupVersion is the group and version of the objects of this package.
	GroupVersion = schema.GroupVersion{Group: "gascity.com", Version: "v1alpha1"}

	// SchemeBuilder registers the types of this package in a runtime.Scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds the types of this package to a runtime.Scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)
