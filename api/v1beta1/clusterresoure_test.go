// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package v1beta1

import (
	"slices"
	"testing"
)

func TestClusterResourceEffectiveOperations(t *testing.T) {
	for _, tc := range []struct {
		name             string
		configured, want []ClusterResourceOperation
	}{
		{"defaults", nil, []ClusterResourceOperation{ClusterResourceOperationList, ClusterResourceOperationGet}},
		{"legacy", []ClusterResourceOperation{ClusterResourceOperationList}, []ClusterResourceOperation{ClusterResourceOperationList, ClusterResourceOperationGet}},
		{"get", []ClusterResourceOperation{ClusterResourceOperationGet}, []ClusterResourceOperation{ClusterResourceOperationGet}},
		{"writes", []ClusterResourceOperation{ClusterResourceOperationDelete, ClusterResourceOperationCreate, ClusterResourceOperationUpdate}, []ClusterResourceOperation{ClusterResourceOperationCreate, ClusterResourceOperationUpdate, ClusterResourceOperationDelete}},
		{"watch is separate", []ClusterResourceOperation{ClusterResourceOperationWatch}, []ClusterResourceOperation{ClusterResourceOperationWatch}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := ClusterResource{Operations: tc.configured}
			if got := rule.EffectiveOperations(); !slices.Equal(got, tc.want) {
				t.Fatalf("operations=%v want=%v", got, tc.want)
			}
			for _, op := range []ClusterResourceOperation{ClusterResourceOperationList, ClusterResourceOperationGet, ClusterResourceOperationWatch, ClusterResourceOperationCreate, ClusterResourceOperationUpdate, ClusterResourceOperationDelete, ClusterResourceOperationPatch, ClusterResourceOperationDeleteCollection} {
				if rule.AllowsOperation(op) != slices.Contains(tc.want, op) {
					t.Fatalf("unexpected operation grant: %s", op)
				}
			}
		})
	}
}
