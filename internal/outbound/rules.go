// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package outbound

import (
	"errors"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
	"github.com/projectcapsule/capsule-proxy/internal/modules/clusterscoped"
	"github.com/projectcapsule/capsule-proxy/internal/runtime/validation"
)

func Validate(setting *v1beta1.GlobalProxySettings, endpoint *Endpoint) error {
	if setting.Spec.Cluster != nil {
		ref := Reference(setting)
		if ref.Name == "" || ref.Namespace == "" || ref.Key == "" {
			return errors.New("outbound kubeconfig Secret name, namespace and key are required")
		}
	}

	for _, global := range setting.Spec.Rules {
		for _, rule := range global.ClusterResources {
			if len(rule.APIGroups) == 0 || len(rule.Resources) == 0 {
				return errors.New("cluster resource API groups and resources must not be empty")
			}

			if setting.Spec.Cluster == nil {
				for _, op := range rule.Operations {
					if op != v1beta1.ClusterResourceOperationList && op != v1beta1.ClusterResourceOperationGet {
						return errors.New("operations other than List/Get require spec.cluster")
					}
				}

				continue
			}

			if rule.Selector != nil && (len(rule.Selector.MatchLabels) > 0 || len(rule.Selector.MatchExpressions) > 0) {
				return errors.New("outbound rules cannot specify label selectors; use destination RBAC")
			}

			for _, configured := range rule.Operations {
				if _, ok := Operation(configured.String()); !ok {
					return errors.New("outbound rule contains an unsupported operation")
				}
			}

			if endpoint == nil {
				continue
			}

			if err := validateDiscoveredRule(rule, endpoint); err != nil {
				return err
			}
		}
	}

	return nil
}

func validateDiscoveredRule(rule v1beta1.ClusterResource, endpoint *Endpoint) error {
	for _, name := range rule.Resources {
		if name == "*" {
			if !hasWildcardResource(rule, endpoint) {
				return errors.New("no cluster-scoped resources match the outbound rule")
			}

			continue
		}

		found := false

		for _, candidate := range endpoint.Candidates(name) {
			gvr, resource := candidate.GVR, candidate.Resource
			if !clusterscoped.MatchesResource(&schema.GroupVersionKind{Group: gvr.Group, Version: gvr.Version, Kind: gvr.Resource}, rule) {
				continue
			}

			if resource.Namespaced {
				return errors.New("outbound rules support only cluster-scoped resources")
			}

			if err := validation.ValidateDiscoveredResource("clusterResources", validation.DiscoveredClusterResource{APIGroup: gvr.Group, Resource: gvr.Resource, Kinds: []string{resource.Kind}, Verbs: resource.Verbs}, rule.EffectiveOperations()); err != nil {
				return err
			}

			found = true
		}

		if !found {
			return errors.New("a configured outbound resource is missing from destination discovery")
		}
	}

	return nil
}

func hasWildcardResource(rule v1beta1.ClusterResource, endpoint *Endpoint) bool {
	for gvr, resource := range endpoint.Resources() {
		if !resource.Namespaced && clusterscoped.MatchesResource(&schema.GroupVersionKind{Group: gvr.Group, Version: gvr.Version, Kind: gvr.Resource}, rule) {
			return true
		}
	}

	return false
}

// Operation maps native Kubernetes verbs, preserving the distinction between
// named deletes and deletecollection, and between Update (PUT) and Patch.
func Operation(verb string) (v1beta1.ClusterResourceOperation, bool) {
	switch strings.ToLower(verb) {
	case "list":
		return v1beta1.ClusterResourceOperationList, true
	case "get":
		return v1beta1.ClusterResourceOperationGet, true
	case "watch":
		return v1beta1.ClusterResourceOperationWatch, true
	case "create":
		return v1beta1.ClusterResourceOperationCreate, true
	case "update":
		return v1beta1.ClusterResourceOperationUpdate, true
	case "patch":
		return v1beta1.ClusterResourceOperationPatch, true
	case "delete":
		return v1beta1.ClusterResourceOperationDelete, true
	case "deletecollection":
		return v1beta1.ClusterResourceOperationDeleteCollection, true
	default:
		return "", false
	}
}
