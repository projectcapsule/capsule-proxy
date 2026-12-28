// Copyright 2020-2025 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package request

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	h "net/http"
	"regexp"
	"strings"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/apiserver/pkg/authentication/user"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/internal/types"
)

var websocketBearerTokenRegexp = regexp.MustCompile(`base64url\.bearer\.authorization\.k8s\.io\.([^,]*)`) //nolint:gochecknoglobals

type userAndGroupsContextKey struct{}

type identityObserverKey struct{}

// WithIdentityObserver lets a request-scoped consumer observe the existing
// authentication result without running a second TokenReview.
func WithIdentityObserver(ctx context.Context, observe func(string, string)) context.Context {
	return context.WithValue(ctx, identityObserverKey{}, observe)
}

type userAndGroupsContextValue struct {
	username string
	groups   []string
}

type http struct {
	*h.Request

	authTypes                  []AuthType
	usernameClaimField         string
	ignoredImpersonationGroups []string
	impersonationGroupsRegexp  *regexp.Regexp
	skipImpersonationReview    bool
	client                     client.Writer

	xfcc_header string
	clientCAs   *x509.CertPool
}

func NewHTTP(
	request *h.Request,
	authTypes []AuthType,
	usernameClaimField string,
	client client.Writer,
	ignoredImpersonationGroups []string,
	impersonationGroupsRegexp *regexp.Regexp,
	skipImpersonationReview bool,
	xfcc_header string,
	clientCAs *x509.CertPool,
) Request {
	return &http{
		Request:                    request,
		authTypes:                  authTypes,
		usernameClaimField:         usernameClaimField,
		client:                     client,
		ignoredImpersonationGroups: ignoredImpersonationGroups,
		impersonationGroupsRegexp:  impersonationGroupsRegexp,
		skipImpersonationReview:    skipImpersonationReview,
		xfcc_header:                xfcc_header,
		clientCAs:                  clientCAs,
	}
}

func ResolveUserAndGroups(
	request *h.Request,
	authTypes []AuthType,
	usernameClaimField string,
	writer client.Writer,
	ignoredImpersonationGroups []string,
	impersonationGroupsRegexp *regexp.Regexp,
	skipImpersonationReview bool,
	xfcc_header string,
	clientCAs *x509.CertPool,
) (*h.Request, string, []string, error) {
	if cachedUsername, cachedGroups, ok := cachedUserAndGroups(request.Context()); ok {
		return request, cachedUsername, cachedGroups, nil
	}

	proxyRequest := NewHTTP(
		request,
		authTypes,
		usernameClaimField,
		writer,
		ignoredImpersonationGroups,
		impersonationGroupsRegexp,
		skipImpersonationReview,
		xfcc_header,
		clientCAs,
	)

	username, groups, err := proxyRequest.GetUserAndGroups()
	if err != nil {
		return request, "", nil, err
	}

	ctx := context.WithValue(request.Context(), userAndGroupsContextKey{}, userAndGroupsContextValue{
		username: username,
		groups:   groups,
	})

	return request.WithContext(ctx), username, groups, nil
}

func (h http) GetHTTPRequest() *h.Request {
	return h.Request
}

//nolint:funlen
func (h http) GetUserAndGroups() (username string, groups []string, err error) {
	if h.Request != nil {
		if cachedUsername, cachedGroups, ok := cachedUserAndGroups(h.Context()); ok {
			return cachedUsername, cachedGroups, nil
		}
	}

	username, groups, err = h.authenticate()
	if err != nil {
		return "", nil, err
	}

	if observe, ok := h.Context().Value(identityObserverKey{}).(func(string, string)); ok {
		authenticated := username
		// Run after the impersonation defers, including on an authorization failure.
		defer func() { observe(authenticated, username) }()
	}

	// In case the requester is asking for impersonation, we have to be sure that's allowed by creating a
	// SubjectAccessReview with the requested data, before proceeding.
	//nolint:nestif
	if impersonateGroups := GetImpersonatingGroups(h.Request, h.ignoredImpersonationGroups, h.impersonationGroupsRegexp); len(impersonateGroups) > 0 {
		if !h.skipImpersonationReview {
			for _, impersonateGroup := range impersonateGroups {
				ac := &authorizationv1.SubjectAccessReview{
					Spec: authorizationv1.SubjectAccessReviewSpec{
						ResourceAttributes: &authorizationv1.ResourceAttributes{
							Verb:     types.ImprisonateVerb,
							Resource: "groups",
							Name:     impersonateGroup,
						},
						User:   username,
						Groups: groups,
					},
				}
				if err = h.client.Create(h.Context(), ac); err != nil {
					return "", nil, err
				}

				if !ac.Status.Allowed {
					return "", nil, NewErrUnauthorized(fmt.Sprintf("the current user %s cannot impersonate the group %s", username, impersonateGroup))
				}
			}
		}

		defer func() {
			groups = impersonateGroups
		}()
	}

	//nolint:nestif
	if impersonateUser := GetImpersonatingUser(h.Request); len(impersonateUser) > 0 {
		if !h.skipImpersonationReview {
			ac := &authorizationv1.SubjectAccessReview{
				Spec: authorizationv1.SubjectAccessReviewSpec{
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Verb:     "impersonate",
						Resource: "users",
						Name:     impersonateUser,
					},
					User:   username,
					Groups: groups,
				},
			}
			if err = h.client.Create(h.Context(), ac); err != nil {
				return "", nil, err
			}

			if !ac.Status.Allowed {
				return "", nil, NewErrUnauthorized(fmt.Sprintf("the current user %s cannot impersonate the user %s", username, impersonateUser))
			}
		}

		// Assign impersonate user after group impersonation with current user
		// As defer func works in LIFO, if user is also impersonating groups, they will be set to correct value in the previous defer func.
		// Otherwise, groups will be set to nil, meaning we are checking just user permissions.
		defer func() {
			username = impersonateUser
			groups = nil

			// If the user is of a service account, replicate the work of the built-in service account token authenticator
			// by appending the expected service account groups:
			// - system:serviceaccounts:<namespace>
			// - system:serviceaccounts
			// - system:authenticated
			if namespace, _, err := serviceaccount.SplitUsername(username); err == nil {
				groups = make([]string, 0, 3)
				groups = append(groups,
					fmt.Sprintf("%s%s", serviceaccount.ServiceAccountGroupPrefix, namespace),
					serviceaccount.AllServiceAccountsGroup,
					user.AllAuthenticated,
				)
			}
		}()
	}

	return username, groups, nil
}

func (h http) processBearerToken() (username string, groups []string, err error) {
	token, err := h.bearerToken()
	if err != nil {
		return "", nil, err
	}

	tr := &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{
			Token: token,
		},
	}

	if err = h.client.Create(h.Context(), tr); err != nil {
		return "", nil, fmt.Errorf("cannot create TokenReview")
	}

	if !tr.Status.Authenticated {
		return "", nil, fmt.Errorf("cannot verify the token due to error")
	}

	if statusErr := tr.Status.Error; len(statusErr) > 0 {
		return "", nil, fmt.Errorf("cannot verify the token due to error")
	}

	return tr.Status.User.Username, tr.Status.User.Groups, nil
}

// Get the JWT from headers
// If there is no Authorizaion Bearer, then try finding the Bearer in Websocket Protocols header. This is for browser support.
func (h http) bearerToken() (string, error) {
	tradBearer := strings.TrimPrefix(h.Header.Get("Authorization"), "Bearer ")
	// Use net/http's canonical spelling to avoid allocating during header lookup.
	wsHeader := h.Header.Get("Sec-Websocket-Protocol") //nolint:canonicalheader

	switch {
	case tradBearer != "":
		return tradBearer, nil
	case wsHeader != "":
		match := websocketBearerTokenRegexp.FindStringSubmatch(wsHeader)
		if len(match) > 1 && match[1] != "" {
			// our token is base64 encoded without padding
			b64decode, err := base64.RawStdEncoding.DecodeString(match[1])
			if err != nil {
				return "", NewErrUnauthorized("failed to decode websocket auth bearer: " + err.Error())
			}

			return string(b64decode), nil
		}

		return "", NewErrUnauthorized("Websocket Protocol token is undefined")
	default:
		return "", NewErrUnauthorized("no authentication headers found. Unauthenticated users are not supported")
	}
}

func cachedUserAndGroups(ctx context.Context) (string, []string, bool) {
	value, ok := ctx.Value(userAndGroupsContextKey{}).(userAndGroupsContextValue)
	if !ok {
		return "", nil, false
	}

	return value.username, value.groups, true
}

func (h http) authenticate() (string, []string, error) {
	for _, authType := range h.authTypes {
		switch authType {
		case BearerToken:
			username, groups, err := h.processBearerToken()
			if err == nil {
				return username, groups, nil
			}

		case TLSCertificate:
			if h.TLS == nil {
				continue
			}

			if pc := h.TLS.PeerCertificates; len(pc) > 0 {
				return pc[0].Subject.CommonName, pc[0].Subject.Organization, nil
			}

		case XForwardedClientCert:
			username, groups, err := h.processXFCC()
			if err == nil {
				return username, groups, nil
			}
		case Anonymous:
			// Explicitly ignored: capsule-proxy does not support unauthenticated users.
			continue
		}
	}

	return "", nil, NewErrUnauthorized("no authentication provider available. unauthenticated users not supported")
}
