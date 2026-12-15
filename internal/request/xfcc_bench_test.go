// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package request

import (
	"crypto/x509"
	"fmt"
	"net/http/httptest"
	"net/url"
	"testing"
)

func BenchmarkXFCCAuthentication(b *testing.B) {
	ca := mustIssueTestCertificate(b, testCertificate{}, "client-ca", nil, func(c *x509.Certificate) {
		c.IsCA = true
		c.KeyUsage |= x509.KeyUsageCertSign
	})
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	untrusted := mustCreateTestCertificate(b, "system:admin", []string{"system:masters"})
	for _, groupCount := range []int{1, 16, 128} {
		groups := make([]string, groupCount)
		for i := range groups {
			groups[i] = fmt.Sprintf("group-%d", i)
		}
		cert := mustIssueTestCertificate(b, ca, "alice", groups, nil)
		header := `Hash=` + sha256Hex(cert.cert.Raw) + `;Cert="` + url.QueryEscape(cert.pem) + `"`
		for _, tc := range []struct {
			name, header string
			wantError    bool
		}{
			{"allow", header, false},
			{"absent", "", true},
			{"missing-hash", `Cert="` + url.QueryEscape(cert.pem) + `"`, true},
			{"hash-mismatch", `Hash=bad;Cert="` + url.QueryEscape(cert.pem) + `"`, true},
			{"untrusted", `Hash=` + sha256Hex(untrusted.cert.Raw) + `;Cert="` + url.QueryEscape(untrusted.pem) + `"`, true},
		} {
			b.Run(fmt.Sprintf("%s/groups=%d", tc.name, groupCount), func(b *testing.B) {
				r := httptest.NewRequest("GET", "/api/v1/namespaces", nil)
				if tc.header != "" {
					r.Header.Set("X-Forwarded-Client-Cert", tc.header)
				}
				h := http{Request: r, authTypes: []AuthType{XForwardedClientCert}, xfcc_header: "X-Forwarded-Client-Cert", clientCAs: roots}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					username, _, err := h.GetUserAndGroups()
					if (err != nil) != tc.wantError || (!tc.wantError && username != "alice") {
						b.Fatalf("identity=%q error=%v", username, err)
					}
				}
			})
		}
		b.Run(fmt.Sprintf("cached/groups=%d", groupCount), func(b *testing.B) {
			r := httptest.NewRequest("GET", "/api/v1/namespaces", nil)
			r.Header.Set("X-Forwarded-Client-Cert", header)
			resolved, _, _, err := ResolveUserAndGroups(r, []AuthType{XForwardedClientCert}, "", nil, nil, nil, false, "X-Forwarded-Client-Cert", roots)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				_, username, _, err := ResolveUserAndGroups(resolved, nil, "", nil, nil, nil, false, "", roots)
				if err != nil || username != "alice" {
					b.Fatalf("identity=%q error=%v", username, err)
				}
			}
		})
		b.Run(fmt.Sprintf("concurrent/groups=%d", groupCount), func(b *testing.B) {
			r := httptest.NewRequest("GET", "/api/v1/namespaces", nil)
			r.Header.Set("X-Forwarded-Client-Cert", header)
			h := http{Request: r, authTypes: []AuthType{XForwardedClientCert}, xfcc_header: "X-Forwarded-Client-Cert", clientCAs: roots}
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					username, _, err := h.GetUserAndGroups()
					if err != nil || username != "alice" {
						b.Fatalf("identity=%q error=%v", username, err)
					}
				}
			})
		})

	}
}
