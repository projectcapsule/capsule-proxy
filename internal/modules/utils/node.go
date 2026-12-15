// Copyright 2020-2025 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"fmt"
	"net/http"

	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"

	"github.com/projectcapsule/capsule-proxy/internal/tenant"
)

func GetNodeSelector(nl *corev1.NodeList, selectors []map[string]string) (*labels.Requirement, error) {
	var names []string

	for _, node := range nl.Items {
		for _, selector := range selectors {
			matches := 0

			for k := range selector {
				if selector[k] == node.GetLabels()[k] {
					matches++
				}
			}

			if matches == len(selector) {
				names = append(names, node.GetName())
			}
		}
	}

	if len(names) > 0 {
		return labels.NewRequirement("kubernetes.io/hostname", selection.In, names)
	}

	return nil, fmt.Errorf("cannot create LabelSelector for the requested Node requirement")
}

func GetNodeSelectors(req *http.Request, proxyTenants []*tenant.ProxyTenant) (selectors []map[string]string) {
	for _, pt := range proxyTenants {
		if pt.ProxySetting[capsulerbac.NodesProxy] == nil || !pt.RequestAllowed(req, capsulerbac.NodesProxy) {
			continue
		}

		selectors = append(selectors, pt.Tenant.Spec.NodeSelector)
	}

	return
}
