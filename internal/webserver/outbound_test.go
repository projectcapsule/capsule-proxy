// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package webserver

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
	"github.com/projectcapsule/capsule-proxy/internal/controllers"
	"github.com/projectcapsule/capsule-proxy/internal/outbound"
)

type outboundFixture struct {
	base         *globalAccessFixture
	endpoint     *outbound.Endpoint
	setting      *v1beta1.GlobalProxySettings
	remote       atomic.Int64
	reviews      atomic.Int64
	last         atomic.Pointer[http.Request]
	allowReview  bool
	remoteStatus int
}

func newOutboundFixture(t testing.TB) *outboundFixture {
	t.Helper()
	f := &outboundFixture{base: newGlobalAccessFixture(t, true, true, true), allowReview: true, remoteStatus: http.StatusCreated}
	f.base.enableAuthorization(t)
	localTransport := f.base.filter.reverseProxy.Transport
	f.base.filter.reverseProxy.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		group, version, isDiscovery := discoveryPath(r.URL.Path)
		if !isDiscovery {
			return localTransport.RoundTrip(r)
		}
		body := `{"apiVersion":"v1","kind":"APIGroupList","groups":[]}`
		if version != "" {
			body = `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"` + group + `/` + version + `","resources":[]}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	f.base.filter.outbound = outbound.NewCache()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version":
			_, _ = io.WriteString(w, `{"major":"1","minor":"37","gitVersion":"v1.37.0"}`)
		case "/api":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIVersions","versions":["v1"]}`)
		case "/api/v1":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"namespaces","kind":"Namespace","namespaced":false,"verbs":["get","list"]}]}`)
		case "/apis":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIGroupList","groups":[{"name":"database.example","versions":[{"groupVersion":"database.example/v1","version":"v1"}],"preferredVersion":{"groupVersion":"database.example/v1","version":"v1"}}]}`)
		case "/apis/database.example/v1":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"database.example/v1","resources":[{"name":"databases","kind":"Database","namespaced":false,"verbs":["get","list","watch","create","update","patch","delete","deletecollection"]},{"name":"databases/status","kind":"Database","namespaced":false,"verbs":["update","patch"]}]}`)
		case "/apis/authorization.k8s.io/v1/subjectaccessreviews":
			f.reviews.Add(1)
			body, readErr := io.ReadAll(r.Body)
			object, _, decodeErr := f.base.filter.universalDecoder.Decode(body, nil, nil)
			if readErr != nil || decodeErr != nil {
				t.Errorf("cannot decode destination review: %v %v", readErr, decodeErr)
				w.WriteHeader(400)
				return
			}
			review := object.(*authorizationv1.SubjectAccessReview)
			if review.Spec.User != "external" || !slices.Contains(review.Spec.Groups, "external-team") {
				t.Errorf("remote review lost authenticated identity: %+v", review.Spec)
			}
			review.Status.Allowed = f.allowReview
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(review)
		default:
			f.remote.Add(1)
			f.last.Store(r.Clone(r.Context()))
			if r.Header.Get("Authorization") != "Bearer destination-token" {
				t.Errorf("destination authentication changed: %v", r.Header)
			}
			w.Header().Set("X-Destination", "preserved")
			w.WriteHeader(f.remoteStatus)
			if r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" {
				review := &authorizationv1.SelfSubjectAccessReview{}
				if err := json.NewDecoder(r.Body).Decode(review); err != nil {
					t.Error(err)
				}
				review.Status.Allowed = f.remoteStatus < 400
				_ = json.NewEncoder(w).Encode(review)
			} else {
				_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","message":"destination response"}`)
			}
		}
	}))
	t.Cleanup(server.Close)
	config := clientcmdapi.NewConfig()
	config.Clusters["remote"] = &clientcmdapi.Cluster{Server: server.URL, CertificateAuthorityData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	config.AuthInfos["proxy"] = &clientcmdapi.AuthInfo{Token: "destination-token"}
	config.Contexts["remote"] = &clientcmdapi.Context{Cluster: "remote", AuthInfo: "proxy"}
	config.CurrentContext = "remote"
	data, err := clientcmd.Write(*config)
	if err != nil {
		t.Fatal(err)
	}
	f.endpoint, err = outbound.NewEndpoint(data, 1000, 2000)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.endpoint.CloseIdleConnections)
	if err = f.endpoint.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.setting = &v1beta1.GlobalProxySettings{ObjectMeta: metav1.ObjectMeta{Name: "remote", UID: "remote", Generation: 1}, Spec: v1beta1.GlobalProxySettingsSpec{Cluster: &v1beta1.ProxyCluster{Kubeconfig: v1beta1.KubeconfigSecretReference{SecretName: "credentials", SecretNamespace: "proxy"}}, Rules: []v1beta1.GlobalSubjectSpec{{Subjects: []v1beta1.GlobalSubject{{Kind: capsulerbac.UserOwner, Name: "external"}}, ClusterResources: []v1beta1.ClusterResource{{APIGroups: []string{"database.example"}, Resources: []string{"databases"}, Operations: []v1beta1.ClusterResourceOperation{v1beta1.ClusterResourceOperationGet, v1beta1.ClusterResourceOperationList, v1beta1.ClusterResourceOperationCreate, v1beta1.ClusterResourceOperationUpdate, v1beta1.ClusterResourceOperationPatch, v1beta1.ClusterResourceOperationDelete, v1beta1.ClusterResourceOperationDeleteCollection, v1beta1.ClusterResourceOperationWatch}}}}}}}
	f.publish(t, f.setting)
	return f
}

func (f *outboundFixture) publish(t testing.TB, setting *v1beta1.GlobalProxySettings) {
	t.Helper()
	if err := f.base.client.Create(t.Context(), setting); err != nil {
		t.Fatal(err)
	}
	f.base.filter.outbound.Track(setting)
	epoch, ok := f.base.filter.outbound.Epoch(setting)
	if !ok {
		t.Fatal("setting not tracked")
	}
	if !f.base.filter.outbound.Publish(setting, epoch, "secret", "1", f.endpoint) {
		t.Fatal("endpoint not published")
	}
}

func (f *outboundFixture) serve(t testing.TB, method, path, body string, headers http.Header) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header = headers.Clone()
	if r.Header == nil {
		r.Header = make(http.Header)
	}
	r.Header.Set("Authorization", "Bearer caller-token")
	w := httptest.NewRecorder()
	f.base.filter.outboundMiddleware(f.base.handler).ServeHTTP(w, r)
	return w
}

func TestOutboundOperationsAndNativeRBAC(t *testing.T) {
	isolateCapsuleIdentities(t)
	controllers.CapsuleUsers.Insert("external")
	for _, tc := range []struct {
		verb, path string
		op         v1beta1.ClusterResourceOperation
	}{
		{http.MethodGet, "?labelSelector=env%3Dshared&limit=5&resourceVersion=17", v1beta1.ClusterResourceOperationList},
		{http.MethodGet, "/example", v1beta1.ClusterResourceOperationGet},
		{http.MethodGet, "?watch=true&resourceVersion=17", v1beta1.ClusterResourceOperationWatch},
		{http.MethodPost, "", v1beta1.ClusterResourceOperationCreate},
		{http.MethodPut, "/example", v1beta1.ClusterResourceOperationUpdate},
		{http.MethodPatch, "/example", v1beta1.ClusterResourceOperationPatch},
		{http.MethodDelete, "/example", v1beta1.ClusterResourceOperationDelete},
		{http.MethodDelete, "", v1beta1.ClusterResourceOperationDeleteCollection},
	} {
		t.Run(tc.op.String(), func(t *testing.T) {
			f := newOutboundFixture(t)
			for _, status := range []int{http.StatusCreated, http.StatusForbidden} {
				f.remoteStatus = status
				path := "/apis/database.example/v1/databases" + tc.path
				w := f.serve(t, tc.verb, path, `{"metadata":{"name":"example"}}`, http.Header{"Impersonate-Uid": {"forged"}, "Impersonate-Extra-Scopes": {"forged"}})
				if w.Code != status || w.Header().Get("X-Destination") != "preserved" || !strings.Contains(w.Body.String(), "destination response") {
					t.Fatalf("native response changed: %d %v %s", w.Code, w.Header(), w.Body)
				}
				forwarded := f.last.Load()
				if forwarded == nil || forwarded.Method != tc.verb || forwarded.URL.RequestURI() != path || forwarded.Header.Get("Impersonate-User") != "external" || !slices.Equal(forwarded.Header.Values("Impersonate-Group"), []string{"external-team"}) || forwarded.Header.Get("Impersonate-Uid") != "" || forwarded.Header.Get("Impersonate-Extra-Scopes") != "" {
					t.Fatalf("incorrect forwarding: %+v", forwarded)
				}
			}
			if f.base.native.Load() != 0 || f.base.writer.tokens.Load() != 2 || f.reviews.Load() != 0 {
				t.Fatalf("unexpected local forwarding/reviews: local=%d tokens=%d remote SAR=%d", f.base.native.Load(), f.base.writer.tokens.Load(), f.reviews.Load())
			}
		})
	}
}

func TestOutboundImpersonationReviewedAtDestination(t *testing.T) {
	isolateCapsuleIdentities(t)
	controllers.CapsuleUsers.Insert("alice")
	for _, allow := range []bool{true, false} {
		t.Run(map[bool]string{true: "allowed", false: "denied"}[allow], func(t *testing.T) {
			f := newOutboundFixture(t)
			if err := f.base.client.Delete(t.Context(), f.setting); err != nil {
				t.Fatal(err)
			}
			f.base.filter.outbound.Remove(f.setting.Name)
			f.setting.Spec.Rules[0].Subjects = []v1beta1.GlobalSubject{{Kind: capsulerbac.UserOwner, Name: "alice"}}
			f.setting.ResourceVersion = ""
			f.publish(t, f.setting)
			f.allowReview = allow
			f.base.writer.reject = true
			w := f.serve(t, http.MethodPost, "/apis/database.example/v1/databases", `{}`, http.Header{"Impersonate-User": {"alice"}, "Impersonate-Group": {"team-a"}})
			if allow {
				if w.Code != http.StatusCreated || f.last.Load().Header.Get("Impersonate-User") != "alice" {
					t.Fatalf("destination allowed identity rejected: %d %s", w.Code, w.Body)
				}
			} else if w.Code != http.StatusForbidden || f.remote.Load() != 0 {
				t.Fatalf("denied identity forwarded: %d remote=%d", w.Code, f.remote.Load())
			}
			if f.base.writer.tokens.Load() != 1 || f.base.writer.reviews.Load() != 0 || f.reviews.Load() != map[bool]int64{true: 2, false: 1}[allow] {
				t.Fatalf("wrong review authority/count: token=%d local SAR=%d remote SAR=%d", f.base.writer.tokens.Load(), f.base.writer.reviews.Load(), f.reviews.Load())
			}
		})
	}
}

func TestOutboundUnavailableConflictAndRevocation(t *testing.T) {
	isolateCapsuleIdentities(t)
	controllers.CapsuleUsers.Insert("external")
	for _, mode := range []string{"secret invalidated", "generation changed", "conflicting destination", "local grant conflict", "same destination", "same destination unready", "unmatched subject", "unmatched operation", "Capsule gate", "deleted setting"} {
		t.Run(mode, func(t *testing.T) {
			f := newOutboundFixture(t)
			want := http.StatusServiceUnavailable
			switch mode {
			case "secret invalidated":
				f.base.filter.outbound.InvalidateSecret(outbound.Reference(f.setting).ObjectKey())
			case "generation changed":
				changed := f.setting.DeepCopy()
				changed.Generation++
				f.base.filter.outbound.Track(changed)
			case "conflicting destination", "local grant conflict", "same destination", "same destination unready":
				other := f.setting.DeepCopy()
				other.Name = "second"
				other.UID = "second"
				other.ResourceVersion = ""
				if mode == "conflicting destination" {
					other.Spec.Cluster.Kubeconfig.SecretName = "different"
				}
				if mode == "local grant conflict" {
					other.Spec.Cluster = nil
					other.Spec.Rules[0].ClusterResources[0].Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"env": "shared"}}
				}
				if other.Spec.Cluster != nil {
					f.publish(t, other)
				} else if err := f.base.client.Create(t.Context(), other); err != nil {
					t.Fatal(err)
				}
				want = http.StatusConflict
				if mode == "same destination" {
					want = http.StatusCreated
				}
				if mode == "same destination unready" {
					f.base.filter.outbound.NotReady(other)
					want = http.StatusServiceUnavailable
				}
			case "unmatched subject":
				f.base.writer.identity.Username = "other"
				want = http.StatusForbidden
			case "unmatched operation":
				f.setting.Spec.Rules[0].ClusterResources[0].Operations = []v1beta1.ClusterResourceOperation{v1beta1.ClusterResourceOperationGet}
				if err := f.base.client.Update(t.Context(), f.setting); err != nil {
					t.Fatal(err)
				}
				want = http.StatusForbidden
			case "Capsule gate":
				controllers.CapsuleUsers.Delete("external")
				defer controllers.CapsuleUsers.Insert("external")
				want = http.StatusForbidden
			case "deleted setting":
				if err := f.base.client.Delete(t.Context(), f.setting); err != nil {
					t.Fatal(err)
				}
				f.base.filter.outbound.Remove(f.setting.Name)
				want = http.StatusForbidden
			}
			w := f.serve(t, http.MethodPost, "/apis/database.example/v1/databases", `{}`, nil)
			if w.Code != want {
				t.Fatalf("status=%d want=%d body=%s", w.Code, want, w.Body)
			}
			if want != http.StatusCreated && f.remote.Load() != 0 {
				t.Fatal("unselected, unavailable or conflicting route forwarded")
			}
			if want == http.StatusServiceUnavailable || want == http.StatusConflict {
				if f.base.native.Load() != 0 {
					t.Fatal("failed outbound route fell back locally")
				}
			}
		})
	}
}

func TestOutboundAccessReviewsAndDiscovery(t *testing.T) {
	isolateCapsuleIdentities(t)
	controllers.CapsuleUsers.Insert("external")
	f := newOutboundFixture(t)
	for _, version := range []string{"v1", "", "*"} {
		body := `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","spec":{"resourceAttributes":{"group":"database.example","version":"` + version + `","resource":"databases","verb":"create"}}}`
		w := f.serve(t, http.MethodPost, "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews", body, http.Header{"Content-Type": {"application/json"}})
		var review authorizationv1.SelfSubjectAccessReview
		if err := json.Unmarshal(w.Body.Bytes(), &review); err != nil || !review.Status.Allowed || w.Code != http.StatusCreated {
			t.Fatalf("remote review changed: %d %s %v", w.Code, w.Body, err)
		}
	}
	for _, path := range []string{"/apis", "/apis/database.example", "/apis/database.example/v1"} {
		w := f.serve(t, http.MethodGet, path, "", nil)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "database.example") {
			t.Fatalf("remote discovery missing: %d %s", w.Code, w.Body)
		}
	}
	grants, err := f.base.filter.globalProxyTenants(t.Context(), "external", nil)
	if err != nil || len(grants) != 0 {
		t.Fatalf("outbound rule leaked local permission: %+v %v", grants, err)
	}
	// Namespace-less reviews of namespaced resources follow the same local
	// path as their all-namespaces LIST requests, even under a remote wildcard.
	f.setting.Spec.Rules[0].ClusterResources[0].APIGroups = []string{"*"}
	f.setting.Spec.Rules[0].ClusterResources[0].Resources = []string{"*"}
	f.setting.Generation++
	if err := f.base.client.Update(t.Context(), f.setting); err != nil { t.Fatal(err) }
	f.base.filter.outbound.Track(f.setting)
	epoch, _ := f.base.filter.outbound.Epoch(f.setting)
	if !f.base.filter.outbound.Publish(f.setting, epoch, "secret", "1", f.endpoint) { t.Fatal("publication failed") }
	before := f.remote.Load()
	for _, path := range []string{"/api/v1/pods", "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews"} {
		method, body := http.MethodGet, ""
		if strings.Contains(path, "selfsubjectaccessreviews") {
			method = http.MethodPost
			body = `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","spec":{"resourceAttributes":{"resource":"pods","verb":"list"}}}`
		}
		w := f.serve(t, method, path, body, http.Header{"Content-Type": {"application/json"}})
		if f.remote.Load() != before || w.Code == http.StatusServiceUnavailable { t.Fatalf("namespaced request/review captured by remote wildcard: %d %s", w.Code, w.Body) }
	}
}

func TestOutboundSubjectBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, user string
		groups     []string
		subject    v1beta1.GlobalSubject
		matched    bool
	}{
		{"User", "external", nil, v1beta1.GlobalSubject{Kind: capsulerbac.UserOwner, Name: "external"}, true},
		{"Group", "member", []string{"external-team"}, v1beta1.GlobalSubject{Kind: capsulerbac.GroupOwner, Name: "external-team"}, true},
		{"User named as group", "external-team", nil, v1beta1.GlobalSubject{Kind: capsulerbac.GroupOwner, Name: "external-team"}, false},
		{"ServiceAccount", "system:serviceaccount:a:reader", nil, v1beta1.GlobalSubject{Kind: capsulerbac.ServiceAccountOwner, Name: "system:serviceaccount:a:reader"}, true},
		{"other ServiceAccount namespace", "system:serviceaccount:b:reader", nil, v1beta1.GlobalSubject{Kind: capsulerbac.ServiceAccountOwner, Name: "system:serviceaccount:a:reader"}, false},
		{"User kind cannot match ServiceAccount", "system:serviceaccount:a:reader", nil, v1beta1.GlobalSubject{Kind: capsulerbac.UserOwner, Name: "system:serviceaccount:a:reader"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.base.filter.requireCapsuleUser = false
			f.base.writer.identity.Username, f.base.writer.identity.Groups = tc.user, tc.groups
			f.setting.Spec.Rules[0].Subjects = []v1beta1.GlobalSubject{tc.subject}
			f.setting.Generation++
			if err := f.base.client.Update(t.Context(), f.setting); err != nil {
				t.Fatal(err)
			}
			f.base.filter.outbound.Track(f.setting)
			epoch, _ := f.base.filter.outbound.Epoch(f.setting)
			if !f.base.filter.outbound.Publish(f.setting, epoch, "secret", "1", f.endpoint) {
				t.Fatal("publication failed")
			}
			w := f.serve(t, http.MethodPost, "/apis/database.example/v1/databases", `{}`, nil)
			if (f.remote.Load() == 1) != tc.matched {
				t.Fatalf("subject boundary changed: remote=%d response=%d %s", f.remote.Load(), w.Code, w.Body)
			}
		})
	}
}

func TestOutboundLocalBypasses(t *testing.T) {
	for _, mode := range []string{"feature gate", "allowed path", "ignored user", "ignored group", "namespaced"} {
		t.Run(mode, func(t *testing.T) {
			f := newOutboundFixture(t)
			path := "/apis/database.example/v1/databases"
			switch mode {
			case "feature gate":
				f.base.filter.gates = newGlobalAccessFixture(t, true, true, false).filter.gates
			case "allowed path":
				f.base.filter.allowedPaths = sets.New(path)
			case "ignored user":
				f.base.filter.ignoredUsernames = sets.New("external")
			case "ignored group":
				f.base.filter.ignoredUserGroups = sets.New("external-team")
			case "namespaced":
				path = "/apis/database.example/v1/namespaces/tenant-a/databases"
			}
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
			r := httptest.NewRequest(http.MethodPost, path, nil)
			r.Header.Set("Authorization", "Bearer caller-token")
			w := httptest.NewRecorder()
			f.base.filter.outboundMiddleware(next).ServeHTTP(w, r)
			if w.Code != http.StatusNoContent || f.remote.Load() != 0 {
				t.Fatalf("local bypass intercepted: %d %s", w.Code, w.Body)
			}
		})
	}
}
