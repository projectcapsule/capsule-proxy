// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package request

import (
	nethttp "net/http"
	"reflect"
	"testing"
)

func TestSanitizeImpersonationHeaders(t *testing.T) {
	t.Parallel()
	for _, headers := range []nethttp.Header{nil, {}, {"Authorization": {"Bearer caller"}, "X-Request-Id": {"keep"}}} {
		r := &nethttp.Request{Header: headers.Clone()}
		SanitizeImpersonationHeaders(r)
		if !reflect.DeepEqual(r.Header, headers) {
			t.Errorf("unrelated headers changed: %v want %v", r.Header, headers)
		}
	}
	r := &nethttp.Request{Header: nethttp.Header{"Authorization": {"Bearer caller"}, "X-Request-Id": {"keep"}}}
	for _, name := range []string{"impersonate-user", "IMPERSONATE-GROUP", "impersonate-uid", "impersonate-extra-scopes", "Impersonate-Extra-example.com%2Frole"} {
		r.Header.Add(name, "first")
		r.Header.Add(name, "second")
	}
	SanitizeImpersonationHeaders(r)
	want := nethttp.Header{"Authorization": {"Bearer caller"}, "X-Request-Id": {"keep"}}
	if !reflect.DeepEqual(r.Header, want) {
		t.Errorf("impersonation headers survived: %v", r.Header)
	}
	SanitizeImpersonationHeaders(r)
	if !reflect.DeepEqual(r.Header, want) {
		t.Errorf("sanitization is not idempotent: %v", r.Header)
	}
}
