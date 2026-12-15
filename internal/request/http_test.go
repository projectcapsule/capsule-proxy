// Copyright 2020-2025 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package request_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/apiserver/pkg/authentication/user"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/internal/request"
)

type testClient func(ctx context.Context, obj client.Object) error

func (t testClient) Delete(ctx context.Context, obj client.Object, _ ...client.DeleteOption) error {
	return t(ctx, obj)
}

func (t testClient) Update(ctx context.Context, obj client.Object, _ ...client.UpdateOption) error {
	return t(ctx, obj)
}

func (t testClient) Patch(ctx context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
	return t(ctx, obj)
}

func (t testClient) DeleteAllOf(ctx context.Context, obj client.Object, _ ...client.DeleteAllOfOption) error {
	return t(ctx, obj)
}

func (t testClient) Create(ctx context.Context, obj client.Object, _ ...client.CreateOption) error {
	return t(ctx, obj)
}

func (t testClient) Apply(ctx context.Context, cfg runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
	return t(ctx, nil)
}

//nolint:funlen
func Test_http_GetUserAndGroups(t *testing.T) {
	t.Parallel()

	type fields struct {
		Request                   *http.Request
		authTypes                 []request.AuthType
		ignoreGroups              []string
		ignoreImpersonationRegexp *regexp.Regexp
		skipImpersonationReview   bool
		usernameClaimField        string
		client                    client.Writer
	}

	tests := []struct {
		name         string
		fields       fields
		wantUsername string
		wantGroups   []string
		wantErr      bool
	}{
		{
			name:    "Unauthenticated",
			wantErr: true,
		},
		{
			name: "Certificate",
			fields: fields{
				Request: &http.Request{
					Header: map[string][]string{
						authenticationv1.ImpersonateGroupHeader: {"ImpersonatedGroup"},
						authenticationv1.ImpersonateUserHeader:  {"ImpersonatedUser"},
					},
					TLS: &tls.ConnectionState{
						PeerCertificates: []*x509.Certificate{
							{
								Subject: pkix.Name{
									CommonName: "nobody",
									Organization: []string{
										"group",
									},
								},
							},
						},
					},
				},
				authTypes: []request.AuthType{
					request.BearerToken,
					request.TLSCertificate,
				},
				client: testClient(func(ctx context.Context, obj client.Object) error {
					ac := obj.(*authorizationv1.SubjectAccessReview)
					ac.Status.Allowed = true

					return nil
				}),
			},
			wantUsername: "ImpersonatedUser",
			wantGroups:   []string{"ImpersonatedGroup"},
			wantErr:      false,
		},
		{
			name: "Certificate-ServiceAccount",
			fields: fields{
				Request: &http.Request{
					Header: map[string][]string{
						authenticationv1.ImpersonateUserHeader: {serviceaccount.ServiceAccountUsernamePrefix + testServiceAccountSuffix},
					},
					TLS: &tls.ConnectionState{
						PeerCertificates: []*x509.Certificate{
							{
								Subject: pkix.Name{
									CommonName: serviceaccount.ServiceAccountUsernamePrefix + testServiceAccountSuffix,
								},
							},
						},
					},
				},
				authTypes: []request.AuthType{
					request.BearerToken,
					request.TLSCertificate,
				},
				client: testClient(func(ctx context.Context, obj client.Object) error {
					ac := obj.(*authorizationv1.SubjectAccessReview)
					ac.Status.Allowed = true

					return nil
				}),
			},
			wantUsername: serviceaccount.ServiceAccountUsernamePrefix + testServiceAccountSuffix,
			wantGroups:   []string{fmt.Sprintf("%s%s", serviceaccount.ServiceAccountGroupPrefix, "ns"), serviceaccount.AllServiceAccountsGroup, user.AllAuthenticated},
			wantErr:      false,
		},
		{
			name: "InvalidBearer",
			fields: fields{
				Request: &http.Request{
					Header: map[string][]string{
						"Authorization": {fmt.Sprintf("Bearer %s", "asdf")},
					},
				},
				authTypes: []request.AuthType{
					request.BearerToken,
					request.TLSCertificate,
				},
				usernameClaimField: "",
				client: testClient(func(ctx context.Context, obj client.Object) error {
					return nil
				}),
			},
			wantUsername: "",
			wantGroups:   nil,
			wantErr:      true,
		},
		{
			name: "TraditionalBearer",
			fields: fields{
				Request: &http.Request{
					Header: map[string][]string{
						"Authorization": {fmt.Sprintf("Bearer %s", "asdf")},
					},
				},
				authTypes: []request.AuthType{
					request.BearerToken,
				},
				usernameClaimField: "",
				client: testClient(func(ctx context.Context, obj client.Object) error {
					tr := obj.(*authenticationv1.TokenReview)

					if tr.Spec.Token == "asdf" {
						tr.Status.Authenticated = true

						return nil
					}

					return fmt.Errorf("failed to match token")
				}),
			},
			wantUsername: "",
			wantGroups:   nil,
			wantErr:      false,
		},
		{
			name: "WebsocketBearer",
			fields: fields{
				Request: &http.Request{
					Header: map[string][]string{
						"Sec-Websocket-Protocol": {"base64url.bearer.authorization.k8s.io.ZmRzYQ"},
					},
				},
				authTypes: []request.AuthType{
					request.BearerToken,
				},
				usernameClaimField: "",
				client: testClient(func(ctx context.Context, obj client.Object) error {
					tr := obj.(*authenticationv1.TokenReview)
					if tr.Spec.Token == "fdsa" {
						tr.Status.Authenticated = true

						return nil
					}

					return fmt.Errorf("failed to match token or decode")
				}),
			},
			wantUsername: "",
			wantGroups:   nil,
			wantErr:      false,
		},
		{
			name: "Certificate-Impersonation",
			fields: fields{
				Request: &http.Request{
					Header: map[string][]string{
						authenticationv1.ImpersonateGroupHeader: {"ImpersonatedGroup", "Regex:Group1", "Regex:Group2", "Regex:DropGroup1", "Regex:DropGroup2"},
						authenticationv1.ImpersonateUserHeader:  {"ImpersonatedUser"},
					},
					TLS: &tls.ConnectionState{
						PeerCertificates: []*x509.Certificate{
							{
								Subject: pkix.Name{
									CommonName: "nobody",
									Organization: []string{
										"group",
									},
								},
							},
						},
					},
				},
				ignoreImpersonationRegexp: regexp.MustCompile("Regex:.*"),
				ignoreGroups:              []string{"Regex:DropGroup1", "Regex:DropGroup2"},
				authTypes: []request.AuthType{
					request.BearerToken,
					request.TLSCertificate,
				},
				client: testClient(func(ctx context.Context, obj client.Object) error {
					ac := obj.(*authorizationv1.SubjectAccessReview)
					ac.Status.Allowed = true

					return nil
				}),
			},
			wantUsername: "ImpersonatedUser",
			wantGroups:   []string{"Regex:Group1", "Regex:Group2"},
			wantErr:      false,
		},
	}
	for _, tt := range tests {
		tc := tt

		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := request.NewHTTP(tc.fields.Request, tc.fields.authTypes, tc.fields.usernameClaimField, tc.fields.client, tc.fields.ignoreGroups, tc.fields.ignoreImpersonationRegexp, tc.fields.skipImpersonationReview, "X-Forwarded-Client-Cert", nil)
			gotUsername, gotGroups, err := req.GetUserAndGroups()
			if (err != nil) != tc.wantErr {
				t.Errorf("GetUserAndGroups() error = %v, wantErr %v", err, tc.wantErr)

				return
			}
			if gotUsername != tc.wantUsername {
				t.Errorf("GetUserAndGroups() gotUsername = %v, want %v", gotUsername, tc.wantUsername)
			}

			sort.Strings(gotGroups)
			sort.Strings(tc.wantGroups)

			if !reflect.DeepEqual(gotGroups, tc.wantGroups) {
				t.Errorf("GetUserAndGroups() gotGroups = %v, want %v", gotGroups, tc.wantGroups)
			}
		})
	}
}

func Test_http_GetUserAndGroups_UsesCachedUserAndGroups(t *testing.T) {
	t.Parallel()

	var tokenReviews int

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Authorization", "Bearer asdf")

	writer := testClient(func(ctx context.Context, obj client.Object) error {
		tokenReviews++

		tr := obj.(*authenticationv1.TokenReview)
		tr.Status.Authenticated = true
		tr.Status.User.Username = "cached-user"
		tr.Status.User.Groups = []string{"cached-group"}

		return nil
	})

	resolved, _, _, err := request.ResolveUserAndGroups(
		req,
		[]request.AuthType{request.BearerToken},
		"",
		writer,
		nil,
		nil,
		false,
		"X-Forwarded-Client-Cert",
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	proxyRequest := request.NewHTTP(
		resolved,
		[]request.AuthType{request.BearerToken},
		"",
		writer,
		nil,
		nil,
		false,
		"X-Forwarded-Client-Cert",
		nil,
	)

	username, groups, err := proxyRequest.GetUserAndGroups()
	if err != nil {
		t.Fatal(err)
	}

	if username != "cached-user" {
		t.Fatalf("username = %q, want cached-user", username)
	}

	if !reflect.DeepEqual(groups, []string{"cached-group"}) {
		t.Fatalf("groups = %v, want [cached-group]", groups)
	}

	if tokenReviews != 1 {
		t.Fatalf("tokenReviews = %d, want 1", tokenReviews)
	}
}

const testServiceAccountSuffix = "ns:account"
