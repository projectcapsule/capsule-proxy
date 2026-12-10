// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package outbound

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func testKubeconfig(t testing.TB, server *httptest.Server) *clientcmdapi.Config {
	t.Helper()
	config := clientcmdapi.NewConfig()
	config.Clusters["target"] = &clientcmdapi.Cluster{Server: server.URL, CertificateAuthorityData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	config.AuthInfos["proxy"] = &clientcmdapi.AuthInfo{Token: "destination-token"}
	config.Contexts["target"] = &clientcmdapi.Context{Cluster: "target", AuthInfo: "proxy"}
	config.CurrentContext = "target"
	return config
}

func encodeConfig(t testing.TB, config *clientcmdapi.Config) []byte {
	t.Helper()
	data, err := clientcmd.Write(*config)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func discoveryResponse(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Content-Type", "application/json")
	var body any
	switch r.URL.Path {
	case "/version":
		body = map[string]string{"major": "1", "minor": "37", "gitVersion": "v1.37.0"}
	case "/api":
		body = map[string]any{"apiVersion": "v1", "kind": "APIVersions", "versions": []string{"v1"}}
	case "/apis":
		body = metav1.APIGroupList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIGroupList"}, Groups: []metav1.APIGroup{{Name: "database.example", Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "database.example/v1", Version: "v1"}}, PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "database.example/v1", Version: "v1"}}}}
	case "/api/v1":
		body = metav1.APIResourceList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIResourceList"}, GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "namespaces", Kind: "Namespace", Verbs: metav1.Verbs{"get", "list"}}, {Name: "pods", Kind: "Pod", Namespaced: true, Verbs: metav1.Verbs{"get", "list"}}}}
	case "/apis/database.example/v1":
		body = metav1.APIResourceList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIResourceList"}, GroupVersion: "database.example/v1", APIResources: []metav1.APIResource{{Name: "databases", Kind: "Database", Verbs: metav1.Verbs{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"}}}}
	default:
		return false
	}
	_ = json.NewEncoder(w).Encode(body)
	return true
}

func TestEndpointConfigAndCredentialBoundary(t *testing.T) {
	var discoveryCalls atomic.Int64
	var forwarded http.Header
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/apis/database.example/v1/databases/example" {
			forwarded = r.Header.Clone()
			if r.URL.RawQuery != "fieldManager=example" || r.Method != http.MethodPut {
				t.Errorf("changed upstream request: %s %s", r.Method, r.URL)
			}
			w.Header().Set("X-Upstream", "preserved")
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte("native response"))
			return
		}
		discoveryCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer destination-token" {
			t.Errorf("discovery lost destination credentials")
		}
		if !discoveryResponse(w, r) {
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	endpoint, err := NewEndpoint(encodeConfig(t, testKubeconfig(t, server)), 20, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer endpoint.CloseIdleConnections()
	if err = endpoint.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := discoveryCalls.Load()
	if err = endpoint.Refresh(t.Context()); err != nil || discoveryCalls.Load() != before {
		t.Fatalf("warm refresh repeated discovery: %d -> %d, %v", before, discoveryCalls.Load(), err)
	}
	_, resource, found := endpoint.Resource("database.example", "*", "databases")
	if !found || resource.Namespaced || resource.Kind != "Database" {
		t.Fatalf("incorrect discovery: %+v found=%t", resource, found)
	}
	snapshot := endpoint.Resources()
	for key, value := range snapshot {
		value.Verbs[0] = "forged"
		snapshot[key] = value
	}
	for _, value := range endpoint.Resources() {
		if value.Verbs[0] == "forged" {
			t.Fatal("discovery snapshot mutation leaked")
		}
	}
	r := httptest.NewRequest(http.MethodPut, "/apis/database.example/v1/databases/example?fieldManager=example", strings.NewReader(`{"metadata":{"name":"example"}}`))
	r.Header.Set("Authorization", "Bearer local-token")
	r.Header.Set("Sec-WebSocket-Protocol", "v5.channel.k8s.io, base64url.bearer.authorization.k8s.io.bG9jYWwtdG9rZW4")
	for _, key := range []string{"Impersonate-User", "Impersonate-Group", "Impersonate-Uid", "Impersonate-Extra-Scopes"} {
		r.Header.Set(key, "forged")
	}
	w := httptest.NewRecorder()
	endpoint.Serve(w, r, "alice", []string{"team-a"})
	if w.Code != http.StatusAccepted || w.Body.String() != "native response" || w.Header().Get("X-Upstream") != "preserved" {
		t.Fatalf("changed native response: %d %s %v", w.Code, w.Body, w.Header())
	}
	if forwarded.Get("Authorization") != "Bearer destination-token" || !reflect.DeepEqual(forwarded.Values("Impersonate-User"), []string{"alice"}) || !reflect.DeepEqual(forwarded.Values("Impersonate-Group"), []string{"team-a"}) || forwarded.Get("Impersonate-Uid") != "" || forwarded.Get("Impersonate-Extra-Scopes") != "" {
		t.Fatalf("incorrect forwarded identity: %v", forwarded)
	}
	if forwarded.Get("Sec-WebSocket-Protocol") != "v5.channel.k8s.io" {
		t.Fatal("local WebSocket authentication leaked or stream protocol changed")
	}
}

func TestOutboundRuleValidation(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !discoveryResponse(w, r) {
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	endpoint, err := NewEndpoint(encodeConfig(t, testKubeconfig(t, server)), 20, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer endpoint.CloseIdleConnections()
	if err = endpoint.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, group, resource string
		valid                 bool
	}{
		{"explicit", "database.example", "databases", true},
		{"wildcard", "database.example", "*", true},
		{"missing wildcard group", "missing.example", "*", false},
		{"missing resource", "database.example", "absent", false},
		{"namespaced", "", "pods", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setting := cacheSetting("a", "secret")
			setting.Spec.Rules[0].ClusterResources[0].APIGroups = []string{tc.group}
			setting.Spec.Rules[0].ClusterResources[0].Resources = []string{tc.resource}
			if err := Validate(setting, endpoint); (err == nil) != tc.valid {
				t.Fatalf("validation=%v, valid=%t", err, tc.valid)
			}
		})
	}
}

func TestEndpointRejectsUnsupportedCredentials(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	for _, tc := range []struct {
		name   string
		change func(*clientcmdapi.Config)
	}{
		{"exec", func(c *clientcmdapi.Config) {
			c.AuthInfos["proxy"].Exec = &clientcmdapi.ExecConfig{Command: "must-not-run"}
		}},
		{"provider", func(c *clientcmdapi.Config) {
			c.AuthInfos["proxy"].AuthProvider = &clientcmdapi.AuthProviderConfig{Name: "oidc"}
		}},
		{"token file", func(c *clientcmdapi.Config) { c.AuthInfos["proxy"].TokenFile = "/must-not-read" }},
		{"CA file", func(c *clientcmdapi.Config) { c.Clusters["target"].CertificateAuthority = "/must-not-read" }},
		{"certificate file", func(c *clientcmdapi.Config) { c.AuthInfos["proxy"].ClientCertificate = "/must-not-read" }},
		{"key file", func(c *clientcmdapi.Config) { c.AuthInfos["proxy"].ClientKey = "/must-not-read" }},
		{"impersonation", func(c *clientcmdapi.Config) { c.AuthInfos["proxy"].Impersonate = "admin" }},
		{"UID", func(c *clientcmdapi.Config) { c.AuthInfos["proxy"].ImpersonateUID = "uid" }},
		{"groups", func(c *clientcmdapi.Config) { c.AuthInfos["proxy"].ImpersonateGroups = []string{"admin"} }},
		{"extras", func(c *clientcmdapi.Config) {
			c.AuthInfos["proxy"].ImpersonateUserExtra = map[string][]string{"scope": {"admin"}}
		}},
		{"HTTP", func(c *clientcmdapi.Config) { c.Clusters["target"].Server = "http://example.invalid" }},
		{"userinfo", func(c *clientcmdapi.Config) { c.Clusters["target"].Server = "https://user:password@example.invalid" }},
		{"query", func(c *clientcmdapi.Config) { c.Clusters["target"].Server = "https://example.invalid?token=secret" }},
		{"anonymous", func(c *clientcmdapi.Config) { c.AuthInfos["proxy"].Token = "" }},
		{"context", func(c *clientcmdapi.Config) { c.CurrentContext = "absent" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testKubeconfig(t, server)
			tc.change(c)
			_, err := NewEndpoint(encodeConfig(t, c), 20, 30)
			if err == nil || strings.Contains(err.Error(), "destination-token") || strings.Contains(err.Error(), "password") {
				t.Fatalf("unsupported credentials accepted or disclosed: %v", err)
			}
		})
	}
	for _, data := range [][]byte{nil, []byte("invalid: [")} {
		if _, err := NewEndpoint(data, 20, 30); err == nil {
			t.Fatal("invalid kubeconfig accepted")
		}
	}
}

func TestEndpointProbeCancellation(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	endpoint, err := NewEndpoint(encodeConfig(t, testKubeconfig(t, server)), 20, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer endpoint.CloseIdleConnections()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = endpoint.Refresh(ctx); err == nil || endpoint.Ready() {
		t.Fatal("canceled probe published readiness")
	}
}
