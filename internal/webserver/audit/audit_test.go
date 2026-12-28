// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	"k8s.io/apimachinery/pkg/util/framer"
)

func TestRules(t *testing.T) {
	for _, rule := range []string{
		"", "secrets", "pods=", "pods=read", "pods=*,get",
		"*.apps=get", "pods..apps=get", "secrets=GET", "pods=get,", "=get",
	} {
		if _, err := New(Options{Enabled: true, Verbs: []string{rule}}, nil); err == nil {
			t.Errorf("accepted %q", rule)
		}
	}
	for _, resource := range []string{"*", "secrets/", "pods.", "/api/v1/secrets"} {
		if _, err := New(Options{Enabled: true, ReturnedObjects: []string{resource}}, nil); err == nil {
			t.Errorf("accepted %q", resource)
		}
	}
	if a, err := New(Options{}, nil); err != nil || a != nil {
		t.Fatal("audit must be opt-in")
	}
	a, out := testAuditor(t, Options{
		Enabled: true,
		Verbs:   []string{"*=*", "deployments.apps=create,update"},
	})

	for _, tc := range []struct {
		verb, path string
		logged     bool
	}{
		{"POST", "/apis/apps/v1/namespaces/team/deployments", true},
		{"PUT", "/apis/apps/v1/namespaces/team/deployments/app", true},
		{"GET", "/apis/apps/v1/namespaces/team/deployments/app", false},
		{"GET", "/apis/apps/v1/namespaces/team/deployments?watch=true", false},
		{"GET", "/apis/apps/v1/namespaces/team/deployments", false},
		{"PATCH", "/apis/apps/v1/namespaces/team/deployments/app", false},
		{"GET", "/api/v1/namespaces/team/secrets", true},
		{"GET", "/_healthz", false},
	} {
		out.Reset()
		h := a.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		response := httptest.NewRecorder()
		h.ServeHTTP(response, httptest.NewRequest(tc.verb, tc.path, nil))
		if response.Code != http.StatusForbidden || (out.Len() > 0) != tc.logged {
			t.Errorf("%s %s: status %d, audit %q", tc.verb, tc.path, response.Code, out.String())
		}
	}
}

func testAuditor(t testing.TB, options Options) (*Auditor, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
		zapcore.Lock(zapcore.AddSync(&out)),
		zap.InfoLevel,
	)
	a, err := newAuditor(options, nil, zap.New(core))
	if err != nil {
		t.Fatal(err)
	}
	return a, &out
}

func events(t *testing.T, out *bytes.Buffer) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n")) {
		if len(line) > partBytes {
			t.Fatalf("event too large: %d", len(line))
		}
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	return records
}

func TestAuditLocalAndForwarded(t *testing.T) {
	a, out := testAuditor(t, Options{Enabled: true})
	_, trusted, _ := net.ParseCIDR("10.0.0.0/8")
	a.trustedProxies = []*net.IPNet{trusted}
	req := httptest.NewRequest("GET", "/api/v1/secrets?labelSelector=app%3Dweb&token=private&command=private", nil)
	req.RemoteAddr = "10.1.1.1:1234"
	req.Header.Set("X-Forwarded-For", "192.0.2.50, 198.51.100.1, 10.2.2.2")
	req.Header.Set("Authorization", "Bearer private")
	req.Header.Set("Audit-ID", "client-id")
	local := a.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	local.ServeHTTP(httptest.NewRecorder(), req)
	got := events(t, out)[0]
	if got["clientIP"] != "198.51.100.1" || got["peerIP"] != "10.1.1.1" ||
		got["outcome"] != "denied" || got["auditID"] != nil || got["upstreamStatus"] != nil ||
		got["uriRedacted"] != true || strings.Contains(out.String(), "private") {
		t.Fatalf("local audit: %v", got)
	}

	out.Reset()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Audit-ID", r.Header.Get("Audit-ID"))
		w.WriteHeader(http.StatusForbidden)
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(u)
	proxy.Transport = a.Transport(http.DefaultTransport)
	proxy.ModifyResponse = func(resp *http.Response) error {
		resp.StatusCode = http.StatusNotFound
		return nil
	}
	req.RemoteAddr = "203.0.113.1:4000"
	recorder := httptest.NewRecorder()
	a.Handler(proxy).ServeHTTP(recorder, req)
	got = events(t, out)[0]
	if got["clientIP"] != "203.0.113.1" || got["requestID"] != got["auditID"] ||
		got["auditID"] != recorder.Header().Get("Audit-ID") || got["auditID"] == "client-id" ||
		got["responseStatus"] != float64(http.StatusNotFound) || got["upstreamStatus"] != float64(http.StatusForbidden) {
		t.Fatalf("forwarded audit: %v", got)
	}
}

type interruptedWriter struct {
	*httptest.ResponseRecorder
	limit int
}

func (w interruptedWriter) Write(p []byte) (int, error) {
	n, _ := w.ResponseRecorder.Write(p[:w.limit])
	return n, io.ErrShortWrite
}

func TestAuditInterruptedResponse(t *testing.T) {
	a, out := testAuditor(t, Options{Enabled: true, ReturnedObjects: []string{"secrets"}})
	const prefix = `{"items":[{"metadata":{"name":"first"}},`
	const body = prefix + `{"metadata":{"name":"second"}}]}`
	response := interruptedWriter{ResponseRecorder: httptest.NewRecorder(), limit: len(prefix)}
	handler := a.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		n, err := io.WriteString(w, body)
		if n != len(prefix) || err != io.ErrShortWrite {
			t.Fatalf("write returned %d, %v", n, err)
		}
	}))
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/secrets", nil))

	records := events(t, out)
	if len(records) != 2 || response.Body.String() != prefix || strings.Contains(out.String(), "second") {
		t.Fatalf("unexpected response or audit events: %q, %v", response.Body, records)
	}
	final := records[1]
	if final["outcome"] != "aborted" || final["captureStatus"] != "partial" ||
		final["responseStatus"] != float64(http.StatusOK) || final["responseBytes"] != float64(len(prefix)) ||
		final["returnedCount"] != float64(1) {
		t.Fatalf("unexpected audit summary: %v", final)
	}
}

func TestCaptureList(t *testing.T) {
	for _, n := range []int{0, 1, 52, 10000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			a, out := testAuditor(t, Options{Enabled: true, ReturnedObjects: []string{"secrets"}})
			list := &corev1.SecretList{
				TypeMeta: metav1.TypeMeta{Kind: "SecretList", APIVersion: "v1"},
				ListMeta: metav1.ListMeta{Continue: "page-2"},
				Items:    make([]corev1.Secret, n),
			}
			for i := range list.Items {
				list.Items[i].Name = fmt.Sprintf("item-%05d", i)
				list.Items[i].Namespace = "team-a"
				list.Items[i].Data = map[string][]byte{"value": []byte("private")}
			}
			body, err := json.Marshal(list)
			if err != nil {
				t.Fatal(err)
			}
			var compressed bytes.Buffer
			z := gzip.NewWriter(&compressed)
			if _, err = z.Write(body); err != nil {
				t.Fatal(err)
			}
			if err = z.Close(); err != nil {
				t.Fatal(err)
			}
			handler := a.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", "gzip")
				_, _ = w.Write(compressed.Bytes())
			}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest("GET", "/api/v1/secrets", nil))
			if !bytes.Equal(response.Body.Bytes(), compressed.Bytes()) || strings.Contains(out.String(), "private") {
				t.Fatal("response changed or data logged")
			}
			records := events(t, out)
			final := records[len(records)-1]
			if final["returnedCount"] != float64(n) || final["parts"] != float64(len(records)-1) || final["captureStatus"] != "complete" || final["hasMore"] != true {
				t.Fatalf("bad summary: %v", final)
			}
			count := 0
			for i, part := range records[:len(records)-1] {
				if part["part"] != float64(i+1) || part["requestID"] != final["requestID"] {
					t.Fatal("invalid part")
				}
				for _, item := range part["returned_objects"].([]any) {
					if item.(map[string]any)["name"] != list.Items[count].Name {
						t.Fatalf("out of order item %d", count)
					}
					count++
				}
			}
			if count != n {
				t.Fatalf("recorded %d of %d", count, n)
			}
		})
	}
}

func TestCaptureFailures(t *testing.T) {
	for _, tc := range []struct{ media, body, status string }{
		{"application/json", "invalid", "failed"},
		{"application/json", `{"items":[{"metadata":{"name":"one"}},`, "partial"},
		{"application/yaml", "unknown", "unsupported"},
		{"application/json;as=Table", "{}", "unsupported"},
	} {
		a, out := testAuditor(t, Options{Enabled: true, ReturnedObjects: []string{"pods"}})
		h := a.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", tc.media)
			_, _ = io.WriteString(w, tc.body)
		}))
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, httptest.NewRequest("GET", "/api/v1/pods", nil))
		records := events(t, out)
		if records[len(records)-1]["captureStatus"] != tc.status || resp.Body.String() != tc.body {
			t.Errorf("capture %q: %v", tc.status, records)
		}
	}
}

func TestProtobufList(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	serializer := protobuf.NewSerializerWithOptions(scheme, scheme, protobuf.SerializerOptions{StreamingCollectionsEncoding: true})
	list := &corev1.SecretList{ListMeta: metav1.ListMeta{Continue: "next"}}
	for i := 0; i < 52; i++ {
		list.Items = append(list.Items, corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("item-%02d", i), Namespace: "team"},
			Data:       map[string][]byte{"value": []byte("private")},
		})
	}
	var body bytes.Buffer
	if err := serializer.Encode(list, &body); err != nil {
		t.Fatal(err)
	}
	a, out := testAuditor(t, Options{Enabled: true, ReturnedObjects: []string{"secrets"}})
	h := a.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", runtime.ContentTypeProtobuf)
		_, _ = w.Write(body.Bytes())
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/v1/secrets", nil))
	records := events(t, out)
	last := records[len(records)-1]
	if last["captureStatus"] != "complete" || last["returnedCount"] != float64(52) || last["hasMore"] != true || strings.Contains(out.String(), "private") {
		t.Fatalf("unexpected summary: %v", last)
	}
}

func TestProtobufWatch(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	serializer := protobuf.NewSerializer(scheme, scheme)
	var body bytes.Buffer
	stream := framer.NewLengthDelimitedFrameWriter(&body)
	for _, kind := range []string{"ADDED", "MODIFIED", "MODIFIED", "DELETED", "ERROR"} {
		var obj runtime.Object = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "secret", ResourceVersion: "10"}}
		if kind == "ERROR" {
			obj = &metav1.Status{Code: 410}
		}
		var raw bytes.Buffer
		if err := serializer.Encode(obj, &raw); err != nil {
			t.Fatal(err)
		}
		event := &metav1.WatchEvent{Type: kind, Object: runtime.RawExtension{Raw: raw.Bytes()}}
		frame, err := event.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = stream.Write(frame); err != nil {
			t.Fatal(err)
		}
	}
	a, out := testAuditor(t, Options{Enabled: true, ReturnedObjects: []string{"secrets"}, WatchReturnedObjects: true})
	h := a.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", runtime.ContentTypeProtobuf+";stream=watch")
		for _, b := range body.Bytes() {
			_, _ = w.Write([]byte{b})
		}
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/v1/secrets?watch=true", nil))
	records := events(t, out)
	if len(records) != 3 || records[1]["event"] != "returned_objects" || records[2]["returnedCount"] != float64(4) || records[2]["streamErrorCode"] != float64(410) || records[2]["captureStatus"] != "complete" {
		t.Fatalf("unexpected events: %v", records)
	}
}

func TestParallelStreams(t *testing.T) {
	a, out := testAuditor(t, Options{Enabled: true, ReturnedObjects: []string{"secrets"}, WatchReturnedObjects: true})
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Audit-ID", r.Header.Get("Audit-ID"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"type":"ADDED","object":{"metadata":{"name":%q}}}`+"\n", r.Header.Get("X-Object"))
		w.(http.Flusher).Flush()
		if r.Header.Get("X-Object") == "first" {
			<-r.Context().Done()
		}
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = a.Transport(upstream.Client().Transport)
	done := make(chan struct{}, 2)
	handler := a.Handler(proxy)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { done <- struct{}{} }()
		handler.ServeHTTP(w, r)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ids := map[string]string{}
	for _, name := range []string{"first", "second"} {
		req, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/api/v1/secrets?watch=true", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Object", name)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.ProtoMajor != 2 {
			t.Fatal("expected HTTP/2")
		}
		ids[name] = resp.Header.Get("Audit-ID")
		if name == "second" {
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
		}
	}
	cancel()
	for range 2 {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("stream did not finish")
		}
	}
	if ids["first"] == "" || ids["first"] == ids["second"] {
		t.Fatal("missing or reused ID")
	}
	records := events(t, out)
	if len(records) != 6 {
		t.Fatalf("unexpected events %v", records)
	}
	for _, event := range records {
		if event["requestID"] != event["auditID"] {
			t.Fatal("inconsistent IDs")
		}
		if event["event"] == "returned_objects" {
			name := event["returned_objects"].([]any)[0].(map[string]any)["name"].(string)
			if ids[name] != event["auditID"] {
				t.Fatal("mixed streams")
			}
		}
		if event["event"] == "watch_finished" && (event["outcome"] == "aborted") != (event["auditID"] == ids["first"]) {
			t.Fatal("wrong completion state")
		}
	}
}
