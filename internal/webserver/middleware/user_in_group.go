// Copyright 2020-2025 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"crypto/x509"
	"errors"
	"net/http"
	"regexp"
	"slices"

	"github.com/go-logr/logr"
	"github.com/gorilla/mux"
	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/internal/controllers"
	req "github.com/projectcapsule/capsule-proxy/internal/request"
	"github.com/projectcapsule/capsule-proxy/internal/tenant"
	weberrors "github.com/projectcapsule/capsule-proxy/internal/webserver/errors"
)

func CheckUserInIgnoredIdentityMiddleware(client client.Writer, log logr.Logger, claim string, authTypes []req.AuthType, ignoredUsernames, ignoredUserGroups sets.Set[string], ignoredImpersonationGroups []string, impersonationGroupsRegexp *regexp.Regexp, skipImpersonationReview bool, xfcc_header string, clientCAs *x509.CertPool, fn func(writer http.ResponseWriter, request *http.Request)) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if ignoredUsernames.Len() == 0 && ignoredUserGroups.Len() == 0 {
				next.ServeHTTP(writer, request)

				return
			}

			request, user, groups, err := req.ResolveUserAndGroups(request, authTypes, claim, client, ignoredImpersonationGroups, impersonationGroupsRegexp, skipImpersonationReview, xfcc_header, clientCAs)
			if err != nil {
				log.Error(err, "Cannot retrieve username and group from request")
				handleResolveUserAndGroupsError(writer, err)

				return
			}

			if identityIsIgnored(user, groups, ignoredUsernames, ignoredUserGroups) {
				log.V(5).Info("current user is ignored by proxy filtering", "user", user)
				fn(writer, request)

				return
			}

			next.ServeHTTP(writer, request)
		})
	}
}

func identityIsIgnored(username string, groups []string, ignoredUsernames, ignoredUserGroups sets.Set[string]) bool {
	return ignoredUsernames.Has(username) || slices.ContainsFunc(groups, ignoredUserGroups.Has)
}

func CheckUserInCapsuleGroupMiddleware(client client.Writer, ownerReader client.Reader, log logr.Logger, claim string, authTypes []req.AuthType, ignoredImpersonationGroups []string, impersonationGroupsRegexp *regexp.Regexp, skipImpersonationReview bool, xfcc_header string, clientCAs *x509.CertPool, impersonate func(http.ResponseWriter, *http.Request)) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			request, user, groups, err := req.ResolveUserAndGroups(request, authTypes, claim, client, ignoredImpersonationGroups, impersonationGroupsRegexp, skipImpersonationReview, xfcc_header, clientCAs)
			if err != nil {
				log.Error(err, "Cannot retrieve username and group from request")
				handleResolveUserAndGroupsError(writer, err)

				return
			}

			log.V(10).Info("request groups", "groups", groups)

			request, capsuleIdentity, err := ResolveCapsuleIdentity(request, user, groups, ownerReader)
			if err != nil {
				weberrors.HandleError(writer, err, "cannot resolve ServiceAccount tenant ownership")

				return
			}

			if capsuleIdentity {
				next.ServeHTTP(writer, request)

				return
			}

			log.V(5).Info("current user is not a Capsule one", "capsule-groups", controllers.CapsuleUserGroups)
			impersonate(writer, request)
		})
	}
}

// ResolveCapsuleIdentity preserves the request-local ownership snapshot for
// promoted ServiceAccounts. Ordinary users need no tenant lookup.
func ResolveCapsuleIdentity(request *http.Request, user string, groups []string, ownerReader client.Reader) (*http.Request, bool, error) {
	if controllers.CapsuleUsers.Has(user) || slices.ContainsFunc(groups, controllers.CapsuleUserGroups.Has) {
		return request, true, nil
	}

	if _, _, parseErr := serviceaccount.SplitUsername(user); parseErr == nil {
		tenants, err := tenant.TenantsForOwner(request.Context(), ownerReader, capsulerbac.ServiceAccountOwner, user)
		if err != nil {
			return request, false, err
		}

		if len(tenants.Items) > 0 {
			ctx := tenant.WithOwnerTenants(request.Context(), capsulerbac.ServiceAccountOwner, user, tenants)

			return request.WithContext(ctx), true, nil
		}
	}

	return request, false, nil
}

func handleResolveUserAndGroupsError(writer http.ResponseWriter, err error) {
	if _, ok := errors.AsType[*req.ErrUnauthorized](err); ok {
		weberrors.HandleUnauthorized(writer, err, "cannot retrieve user and group from the request")

		return
	}

	weberrors.HandleError(writer, err, "cannot retrieve user and group from the request")
}
