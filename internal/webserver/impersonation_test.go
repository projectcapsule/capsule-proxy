// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package webserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/gorilla/mux"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/internal/request"
)

type impersonationReviews struct {
	client.Writer
	identity authenticationv1.UserInfo
	allow    bool
	failure  error
	tokens   int
	reviewed []string
}

func (w *impersonationReviews) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	if w.failure != nil {
		return w.failure
	}
	switch obj := obj.(type) {
	case *authenticationv1.TokenReview:
		w.tokens++
		obj.Status.Authenticated = true
		obj.Status.User = w.identity
	case *authorizationv1.SubjectAccessReview:
		w.reviewed = append(w.reviewed, obj.Spec.ResourceAttributes.Resource+"/"+obj.Spec.ResourceAttributes.Name)
		obj.Status.Allowed = w.allow
	}
	return nil
}

func impersonationFilter() (*kubeFilter, *impersonationReviews) {
	w := &impersonationReviews{identity: authenticationv1.UserInfo{Username: "tenant-a-owner", Groups: []string{"tenant-a-members"}}, allow: true}
	n := &kubeFilter{authTypes: []request.AuthType{request.BearerToken}, writer: w, bearerToken: "proxy-token", log: logr.Discard()}
	n.reverseProxy = httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "https", Host: "api.example"})
	return n, w
}

func TestImpersonationForwardingUsesResolvedIdentity(t *testing.T) {
	for _, skip := range []bool{false, true} {
		for _, tc := range []struct {
			name        string
			user        []string
			groups      []string
			filter      string
			ignored     []string
			deny        bool
			failure     error
			wantUser    string
			wantGroups  []string
			wantReviews []string
		}{
			{name: "authenticated identity", wantUser: "tenant-a-owner", wantGroups: []string{"tenant-a-members"}},
			{name: "allowed identity replaces duplicate users", user: []string{"tenant-reader", "cluster-admin"}, groups: []string{"tenant-readers"}, wantUser: "tenant-reader", wantGroups: []string{"tenant-readers"}, wantReviews: []string{"groups/tenant-readers", "users/tenant-reader"}},
			{name: "regexp excludes privileged group", groups: []string{"system:masters", "tenant-readers"}, filter: "^tenant-", wantUser: "tenant-a-owner", wantGroups: []string{"tenant-readers"}, wantReviews: []string{"groups/tenant-readers"}},
			{name: "ignored group is removed", groups: []string{"tenant-readers", "system:masters"}, ignored: []string{"^system:masters$"}, wantUser: "tenant-a-owner", wantGroups: []string{"tenant-readers"}, wantReviews: []string{"groups/tenant-readers"}},
			{name: "all inbound groups excluded", groups: []string{"system:masters"}, filter: "^tenant-", wantUser: "tenant-a-owner", wantGroups: []string{"tenant-a-members"}},
			{name: "native groups do not duplicate", groups: []string{"tenant-readers"}, wantUser: "tenant-a-owner", wantGroups: []string{"tenant-readers"}, wantReviews: []string{"groups/tenant-readers"}},
			{name: "denied group", groups: []string{"system:masters"}, deny: true, wantUser: "tenant-a-owner", wantGroups: []string{"system:masters"}, wantReviews: []string{"groups/system:masters"}},
			{name: "denied user", user: []string{"cluster-admin"}, deny: true, wantUser: "cluster-admin", wantReviews: []string{"users/cluster-admin"}},
			{name: "review failure", failure: errors.New("review unavailable")},
		} {
			name := tc.name + "/reviewed"
			if skip {
				name = tc.name + "/skip-review"
			}
			t.Run(name, func(t *testing.T) {
				n, w := impersonationFilter()
				n.skipImpersonationReview = skip
				w.allow, w.failure = !tc.deny, tc.failure
				if tc.filter != "" {
					n.impersonationGroupsRegexp = regexp.MustCompile(tc.filter)
				}
				n.ignoredImpersonationGroups = tc.ignored
				var forwarded *http.Request
				n.reverseProxy.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					forwarded = r
					return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{"X-Upstream": {"preserved"}}, Body: http.NoBody, Request: r}, nil
				})
				router := mux.NewRouter()
				router.Use(n.reverseProxyMiddleware)
				router.PathPrefix("/").HandlerFunc(n.impersonateHandler)
				r := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/tenant-b/secrets?limit=5", nil)
				r.Header.Set("Authorization", "Bearer tenant-token")
				r.Header.Set("X-Request-ID", "preserved")
				r.Header.Set("Impersonate-Uid", "forged-uid")
				r.Header.Add("Impersonate-Extra-scopes", "tenant-b-admin")
				r.Header.Add("Impersonate-Extra-example.com%2Frole", "admin")
				r.Header.Add("Connection", "Impersonate-User, X-Hop")
				r.Header.Set("X-Hop", "remove")
				for _, user := range tc.user {
					r.Header.Add(authenticationv1.ImpersonateUserHeader, user)
				}
				for _, group := range tc.groups {
					r.Header.Add(authenticationv1.ImpersonateGroupHeader, group)
				}
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, r)
				if tc.failure != nil || (tc.deny && !skip) {
					if forwarded != nil || recorder.Code < 400 {
						t.Fatalf("rejected request forwarded: status=%d request=%v", recorder.Code, forwarded)
					}
					return
				}
				if forwarded == nil || recorder.Code != http.StatusNoContent || recorder.Header().Get("X-Upstream") != "preserved" {
					t.Fatalf("forwarding failed: status=%d body=%s", recorder.Code, recorder.Body.String())
				}
				if !slices.Equal(forwarded.Header.Values(authenticationv1.ImpersonateUserHeader), []string{tc.wantUser}) || !slices.Equal(forwarded.Header.Values(authenticationv1.ImpersonateGroupHeader), tc.wantGroups) {
					t.Errorf("forwarded identity: %v", forwarded.Header)
				}
				for key := range forwarded.Header {
					if strings.EqualFold(key, authenticationv1.ImpersonateUIDHeader) || strings.HasPrefix(key, authenticationv1.ImpersonateUserExtraHeaderPrefix) {
						t.Errorf("unresolved impersonation attribute forwarded: %s", key)
					}
				}
				if forwarded.Header.Get("Authorization") != "Bearer proxy-token" || forwarded.Header.Get("X-Request-ID") != "preserved" || forwarded.Header.Get("X-Hop") != "" || forwarded.URL.RawQuery != "limit=5" {
					t.Errorf("incorrect forwarded request: %v %s", forwarded.Header, forwarded.URL)
				}
				wantReviews := tc.wantReviews
				if skip {
					wantReviews = nil
				}
				if w.tokens != 1 || !slices.Equal(w.reviewed, wantReviews) {
					t.Errorf("reviews: token=%d SAR=%v, want one token and %v", w.tokens, w.reviewed, wantReviews)
				}
			})
		}
	}
}

func TestFilteredForwardingStripsImpersonation(t *testing.T) {
	for _, skip := range []bool{false, true} {
		n, _ := impersonationFilter()
		n.skipImpersonationReview = skip
		r := httptest.NewRequest(http.MethodGet, "/api/v1/secrets?labelSelector=app%3Dexample&limit=5", nil)
		for _, key := range []string{"Impersonate-User", "Impersonate-Group", "Impersonate-Uid", "Impersonate-Extra-Scopes"} {
			r.Header.Set(key, "forged")
		}
		n.handleRequest(r, labels.SelectorFromSet(labels.Set{"tenant": "a"}), "tenant-a-owner")
		if !reflect.DeepEqual(r.Header, http.Header{"Authorization": {"Bearer proxy-token"}}) || r.URL.Query().Get("labelSelector") != "app=example,tenant=a" || r.URL.Query().Get("limit") != "5" {
			t.Errorf("skip=%t: filtered request changed: headers=%v query=%s", skip, r.Header, r.URL.RawQuery)
		}
	}
}
