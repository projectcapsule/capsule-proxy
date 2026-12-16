// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package webserver

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/projectcapsule/capsule-proxy/internal/request"
)

// Isolate forwarding work from unchanged upstream authentication/review I/O.
// The resolved identity remains request-local, as in the composed proxy path.
func BenchmarkImpersonationForwarding(b *testing.B) {
	for _, groups := range []int{0, 16} {
		for _, mode := range []string{"clean", "untrusted", "skip-review"} {
			b.Run(fmt.Sprintf("groups=%d/%s", groups, mode), func(b *testing.B) {
				n, w := impersonationFilter()
				w.identity.Groups = make([]string, groups)
				for i := range w.identity.Groups {
					w.identity.Groups[i] = fmt.Sprintf("tenant-group-%d", i)
				}
				n.skipImpersonationReview = mode == "skip-review"
				r := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/tenant-a/secrets", nil)
				r.Header.Set("Authorization", "Bearer tenant-token")
				if mode != "clean" {
					n.impersonationGroupsRegexp = regexp.MustCompile("^tenant-")
					r.Header.Set("Impersonate-Group", "system:masters")
					r.Header.Set("Impersonate-Extra-Scopes", "admin")
					r.Header.Set("Impersonate-Uid", "forged")
				}
				resolved, _, _, err := request.ResolveUserAndGroups(r, n.authTypes, "", w, nil, n.impersonationGroupsRegexp, n.skipImpersonationReview, "", nil)
				if err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					r := resolved.Clone(resolved.Context())
					response := httptest.NewRecorder()
					n.impersonateHandler(response, r)
					if response.Body.Len() != 0 || r.Header.Get("Authorization") != "Bearer proxy-token" || r.Header.Get("Impersonate-User") != "tenant-a-owner" {
						b.Fatal("invalid forwarding result")
					}
				}
				b.StopTimer()
				if w.tokens != 1 || len(w.reviewed) != 0 {
					b.Fatalf("forwarding repeated identity resolution: tokens=%d reviews=%v", w.tokens, w.reviewed)
				}
			})
		}
	}
}
