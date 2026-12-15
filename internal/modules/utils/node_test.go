// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"

	"github.com/projectcapsule/capsule-proxy/internal/tenant"
)

func nodeTenant(selector map[string]string, operations *tenant.Operations) *tenant.ProxyTenant {
	return &tenant.ProxyTenant{
		Tenant:       capsulev1beta2.Tenant{Spec: capsulev1beta2.TenantSpec{NodeSelector: selector}},
		ProxySetting: map[capsulerbac.ProxyServiceKind]*tenant.Operations{capsulerbac.NodesProxy: operations},
	}
}

func TestGetNodeSelectorsRequiresOperation(t *testing.T) {
	a, b := map[string]string{"tenant": "a"}, map[string]string{"tenant": "b"}
	for _, tc := range []struct {
		name, method string
		operations   tenant.Operations
		allowed      bool
	}{
		{"default deny", http.MethodGet, tenant.Operations{}, false},
		{"list also grants get and watch", http.MethodGet, tenant.Operations{List: true}, true},
		{"list does not grant update", http.MethodPut, tenant.Operations{List: true}, false},
		{"update requires list", http.MethodPatch, tenant.Operations{Update: true}, false},
		{"update", http.MethodPut, tenant.Operations{List: true, Update: true}, true},
		{"patch", http.MethodPatch, tenant.Operations{List: true, Update: true}, true},
		{"delete requires list", http.MethodDelete, tenant.Operations{Delete: true}, false},
		{"delete", http.MethodDelete, tenant.Operations{List: true, Delete: true}, true},
		{"create unsupported", http.MethodPost, tenant.Operations{List: true, Update: true, Delete: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profiles := []*tenant.ProxyTenant{nodeTenant(a, &tc.operations), nodeTenant(b, &tenant.Operations{})}
			before := profiles[0].Tenant.DeepCopy()
			got := GetNodeSelectors(httptest.NewRequest(tc.method, "/api/v1/nodes?watch=true", nil), profiles)
			var want []map[string]string
			if tc.allowed {
				want = []map[string]string{a}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("selectors=%v, want %v", got, want)
			}
			if !reflect.DeepEqual(&profiles[0].Tenant, before) {
				t.Fatal("mutated tenant input")
			}
		})
	}
}

func TestGetNodeSelectorsEmptyAndMissingSettings(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil)
	for _, profiles := range [][]*tenant.ProxyTenant{nil, {{}}, {nodeTenant(nil, nil)}} {
		if got := GetNodeSelectors(req, profiles); len(got) != 0 {
			t.Fatalf("missing permission returned selectors: %v", got)
		}
	}
	for _, selector := range []map[string]string{nil, {}} {
		got := GetNodeSelectors(req, []*tenant.ProxyTenant{nodeTenant(selector, &tenant.Operations{List: true})})
		if len(got) != 1 || !reflect.DeepEqual(got[0], selector) {
			t.Fatalf("explicit grant with unrestricted selector lost: %v", got)
		}
	}
}

func BenchmarkGetNodeSelectors(b *testing.B) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil)
	for _, count := range []int{1, 16, 128} {
		for _, mode := range []string{"allow", "deny", "mixed", "native"} {
			b.Run(fmt.Sprintf("%s/tenants=%d", mode, count), func(b *testing.B) {
				req := req
				if mode == "native" {
					req = httptest.NewRequest(http.MethodPatch, "/api/v1/nodes/selected", nil)
				}
				profiles := make([]*tenant.ProxyTenant, count)
				for i := range profiles {
					profiles[i] = nodeTenant(map[string]string{"tenant": fmt.Sprint(i)}, &tenant.Operations{List: mode == "allow" || mode == "native" || mode == "mixed" && i%2 == 0})
				}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					GetNodeSelectors(req, profiles)
				}
			})
		}
	}
}
