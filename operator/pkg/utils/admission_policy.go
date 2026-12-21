// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package utils

import (
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"
)

// validatingAdmissionPolicyMinVersion is the first Kubernetes release that serves
// admissionregistration.k8s.io/v1 ValidatingAdmissionPolicy.
var validatingAdmissionPolicyMinVersion = version.MustParseGeneric("1.30.0")

// ValidatingAdmissionPolicySupportedForVersion reports whether a cluster with the given
// Kubernetes version (for example ManagedCluster status.version.kubernetes, "v1.31.6")
// serves admissionregistration.k8s.io/v1 ValidatingAdmissionPolicy. An unknown version
// reports false so that no manifest the cluster cannot apply is rendered.
func ValidatingAdmissionPolicySupportedForVersion(kubeVersion string) bool {
	v, err := version.ParseGeneric(kubeVersion)
	if err != nil {
		return false
	}
	return v.AtLeast(validatingAdmissionPolicyMinVersion)
}

// ValidatingAdmissionPolicySupported reports whether the API server behind dc serves
// admissionregistration.k8s.io/v1 ValidatingAdmissionPolicy and its binding.
func ValidatingAdmissionPolicySupported(dc discovery.DiscoveryInterface) bool {
	resources, err := dc.ServerResourcesForGroupVersion("admissionregistration.k8s.io/v1")
	if err != nil || resources == nil {
		return false
	}
	policy, binding := false, false
	for _, r := range resources.APIResources {
		switch r.Name {
		case "validatingadmissionpolicies":
			policy = true
		case "validatingadmissionpolicybindings":
			binding = true
		}
	}
	return policy && binding
}
