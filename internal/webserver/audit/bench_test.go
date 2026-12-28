// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func BenchmarkAudit(b *testing.B) {
	var list strings.Builder

	list.WriteString(`{"kind":"SecretList","apiVersion":"v1","items":[`)
	for i := range 100 {
		if i > 0 {
			list.WriteByte(',')
		}

		fmt.Fprintf(&list, `{"metadata":{"name":"object-%d","namespace":"team","uid":"test-uid-%d","resourceVersion":"1000"},"data":{"key":"dGVzdA=="}}`, i, i)
	}
	list.WriteString("]}")

	const path = "/api/v1/namespaces/team/secrets"
	const listPath = path + "?labelSelector=app%3Dtest"

	for _, tc := range []struct {
		name    string
		options Options
		path    string
		status  int
		body    []byte
	}{
		{
			name:   "disabled",
			path:   listPath,
			status: http.StatusOK,
			body:   []byte(list.String()),
		},
		{
			name:    "excluded",
			options: Options{Enabled: true, Verbs: []string{"secrets=get"}},
			path:    listPath,
			status:  http.StatusOK,
			body:    []byte(list.String()),
		},
		{
			name:    "summary",
			options: Options{Enabled: true},
			path:    listPath,
			status:  http.StatusOK,
			body:    []byte(list.String()),
		},
		{
			name:    "denied",
			options: Options{Enabled: true, ReturnedObjects: []string{"secrets"}},
			path:    listPath,
			status:  http.StatusForbidden,
			body:    []byte(`{"kind":"Status","reason":"Forbidden","code":403}`),
		},
		{
			name:    "get",
			options: Options{Enabled: true, ReturnedObjects: []string{"secrets"}},
			path:    path + "/object-0",
			status:  http.StatusOK,
			body:    []byte(`{"metadata":{"name":"object-0","namespace":"team","uid":"test-uid-0","resourceVersion":"1000"},"data":{"key":"dGVzdA=="}}`),
		},
		{
			name:    "objects",
			options: Options{Enabled: true, ReturnedObjects: []string{"secrets"}},
			path:    listPath,
			status:  http.StatusOK,
			body:    []byte(list.String()),
		},
		{
			name:    "watch",
			options: Options{Enabled: true, ReturnedObjects: []string{"secrets"}, WatchReturnedObjects: true},
			path:    path + "?watch=true",
			status:  http.StatusOK,
			body:    []byte(strings.Repeat(`{"type":"MODIFIED","object":{"metadata":{"name":"object-0","namespace":"team"}}}`+"\n", 100)),
		},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.status != http.StatusOK {
					w.WriteHeader(tc.status)
				}
				if _, err := w.Write(tc.body); err != nil {
					b.Fatal(err)
				}
			})

			core := zapcore.NewCore(
				zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
				zapcore.AddSync(io.Discard),
				zap.InfoLevel,
			)
			auditor, err := newAuditor(tc.options, nil, zap.New(core))
			if err != nil {
				b.Fatal(err)
			}
			if auditor != nil {
				handler = auditor.Handler(handler)
			}

			b.ReportAllocs()
			b.SetBytes(int64(len(tc.body)))
			b.ResetTimer()
			for range b.N {
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, req)
				if response.Code != tc.status || !bytes.Equal(response.Body.Bytes(), tc.body) {
					b.Fatalf("unexpected response: status %d, size %d", response.Code, response.Body.Len())
				}
			}
		})
	}
}
