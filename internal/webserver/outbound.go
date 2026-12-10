// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package webserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	requestinfo "k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
	"github.com/projectcapsule/capsule-proxy/internal/features"
	"github.com/projectcapsule/capsule-proxy/internal/indexer"
	"github.com/projectcapsule/capsule-proxy/internal/modules/clusterscoped"
	"github.com/projectcapsule/capsule-proxy/internal/outbound"
	req "github.com/projectcapsule/capsule-proxy/internal/request"
	"github.com/projectcapsule/capsule-proxy/internal/webserver/middleware"
)

const outboundStatusKind = "Status"

var outboundRequestInfo = requestinfo.RequestInfoFactory{APIPrefixes: sets.NewString("api", "apis"), GrouplessAPIPrefixes: sets.NewString("api")}

var errOutboundConflict = errors.New("matching GlobalProxySettings select conflicting cluster destinations")

//nolint:contextcheck // Routing lookups and review callbacks use the same HTTP request context.
func (n *kubeFilter) outboundMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.outbound == nil || !n.gates.Enabled(features.ProxyClusterScoped) || (n.allowedPaths.Has(r.URL.Path) && r.URL.Path != "/api" && r.URL.Path != "/apis") {
			next.ServeHTTP(w, r)

			return
		}

		if !n.outbound.HasDestinations() && n.outbound.Synced() {
			next.ServeHTTP(w, r)

			return
		}

		gvk, verb, resourceRequest, err := n.outboundRequest(r)
		if err != nil {
			writeOutboundError(w, err)

			return
		}

		if !resourceRequest {
			n.outboundDiscovery(next, w, r)

			return
		}

		if !n.outbound.MayRoute(gvk) {
			next.ServeHTTP(w, r)

			return
		}

		if !n.outbound.Synced() {
			writeOutboundError(w, apierrors.NewServiceUnavailable("outbound settings are initializing"))

			return
		}

		operation, supported := outbound.Operation(verb)
		if !supported {
			next.ServeHTTP(w, r)

			return
		}

		var endpoint *outbound.Endpoint

		resolved, user, groups, err := req.ResolveUserAndGroupsAtTarget(r, n.authTypes, n.usernameClaimField, n.writer, n.ignoredImpersonationGroups, n.impersonationGroupsRegexp, n.skipImpersonationReview, n.xfcc_header, func(user string, groups []string) (client.Writer, error) {
			if n.ignoredUsernames.Has(user) || slices.ContainsFunc(groups, n.ignoredUserGroups.Has) {
				return nil, nil
			}

			var lookupErr error

			endpoint, lookupErr = n.selectOutbound(r.Context(), user, groups, gvk, operation)
			if lookupErr != nil || endpoint == nil {
				return nil, lookupErr
			}

			return endpoint.Reviewer, nil
		})
		if err != nil {
			if _, ok := err.(apierrors.APIStatus); ok {
				writeOutboundError(w, err)
			} else {
				n.handleResolveUserAndGroupsError(w, err)
			}

			return
		}

		if endpoint == nil {
			next.ServeHTTP(w, resolved)

			return
		}

		if n.requireCapsuleUser {
			var capsuleIdentity bool

			resolved, capsuleIdentity, err = middleware.ResolveCapsuleIdentity(resolved, user, groups, n.managerReader)
			if err != nil {
				writeOutboundError(w, apierrors.NewInternalError(err))

				return
			}

			if !capsuleIdentity {
				writeOutboundError(w, apierrors.NewForbidden(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, "", nil))

				return
			}
		}

		n.removingHopByHopHeaders(resolved)
		endpoint.Serve(w, resolved, user, groups)
	})
}

//nolint:nilerr // Malformed paths are forwarded for native API validation.
func (n *kubeFilter) outboundRequest(r *http.Request) (schema.GroupVersionKind, string, bool, error) {
	if r.Method == http.MethodPost && r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" && n.outbound.HasDestinations() {
		return n.outboundReviewRequest(r)
	}

	info, err := outboundRequestInfo.NewRequestInfo(r)
	if err != nil || !info.IsResourceRequest || info.Namespace != "" {
		return schema.GroupVersionKind{}, "", false, nil
	}

	if n.namespacedResources.Has(info.APIGroup + "/" + info.Resource) {
		return schema.GroupVersionKind{}, "", false, nil
	}

	resource := info.Resource
	if info.Subresource != "" {
		resource += "/" + info.Subresource
	}

	return schema.GroupVersionKind{Group: info.APIGroup, Version: info.APIVersion, Kind: resource}, info.Verb, true, nil
}

//nolint:nilerr // Malformed reviews are forwarded for native API validation.
func (n *kubeFilter) outboundReviewRequest(r *http.Request) (schema.GroupVersionKind, string, bool, error) {
	const limit = 3 * 1024 * 1024

	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return schema.GroupVersionKind{}, "", false, apierrors.NewBadRequest("cannot read self-review request")
	}

	_ = r.Body.Close()

	r.Body = io.NopCloser(bytes.NewReader(body))
	if len(body) > limit {
		return schema.GroupVersionKind{}, "", false, apierrors.NewRequestEntityTooLargeError("self-review request exceeds Kubernetes request limit")
	}

	obj, _, err := n.universalDecoder.Decode(body, nil, nil)
	if err != nil {
		return schema.GroupVersionKind{}, "", false, nil
	}

	review, ok := obj.(*authorizationv1.SelfSubjectAccessReview)
	if !ok || review.Spec.ResourceAttributes == nil {
		return schema.GroupVersionKind{}, "", false, nil
	}

	a := review.Spec.ResourceAttributes
	if a.Namespace != "" || n.namespacedResources.Has(a.Group+"/"+a.Resource) {
		return schema.GroupVersionKind{}, "", false, nil
	}

	resource := a.Resource
	if a.Subresource != "" {
		resource += "/" + a.Subresource
	}

	return schema.GroupVersionKind{Group: a.Group, Version: a.Version, Kind: resource}, a.Verb, true, nil
}

func (n *kubeFilter) outboundSettings(ctx context.Context, user string, groups []string) ([]v1beta1.GlobalProxySettings, error) {
	kind := capsulerbac.UserOwner
	if _, _, err := serviceaccount.SplitUsername(user); err == nil {
		kind = capsulerbac.ServiceAccountOwner
	}

	keys := sets.New(kind.String() + ":" + user)
	for _, group := range groups {
		keys.Insert(capsulerbac.GroupOwner.String() + ":" + group)
	}

	var result []v1beta1.GlobalProxySettings

	seen := sets.New[string]()

	for key := range keys {
		list := &v1beta1.GlobalProxySettingsList{}
		if err := n.managerReader.List(ctx, list, client.MatchingFields{indexer.GlobalKindField: key}); err != nil {
			return nil, apierrors.NewServiceUnavailable("cannot resolve outbound settings")
		}

		for _, setting := range list.Items {
			if !seen.Has(setting.Name) {
				seen.Insert(setting.Name)
				result = append(result, setting)
			}
		}
	}

	return result, nil
}

func matchesOutboundSubject(subjects []v1beta1.GlobalSubject, user string, groups []string) bool {
	kind := capsulerbac.UserOwner
	if _, _, err := serviceaccount.SplitUsername(user); err == nil {
		kind = capsulerbac.ServiceAccountOwner
	}

	for _, subject := range subjects {
		if subject.Kind == kind && subject.Name == user {
			return true
		}

		if subject.Kind == capsulerbac.GroupOwner && slices.Contains(groups, subject.Name) {
			return true
		}
	}

	return false
}

func matchesOutboundResource(gvk schema.GroupVersionKind, rule v1beta1.ClusterResource) bool {
	if gvk.Version == "" || gvk.Version == "*" {
		// An unversioned access review asks about the same group/resource in any
		// served version. RBAC itself does not authorize by API version.
		for _, group := range rule.APIGroups {
			candidate := rule

			candidate.APIGroups = []string{strings.SplitN(group, "/", 2)[0]}
			if clusterscoped.MatchesResource(&gvk, candidate) {
				return true
			}
		}

		return false
	}

	return clusterscoped.MatchesResource(&gvk, rule)
}

func (n *kubeFilter) selectOutbound(ctx context.Context, user string, groups []string, gvk schema.GroupVersionKind, op v1beta1.ClusterResourceOperation) (*outbound.Endpoint, error) {
	settings, err := n.outboundSettings(ctx, user, groups)
	if err != nil {
		return nil, err
	}

	var (
		selected    *v1beta1.GlobalProxySettings
		selectedRef outbound.SecretReference
		endpoint    *outbound.Endpoint
		unavailable error
	)

	local := false

	for i := range settings {
		setting := &settings[i]
		checked := false

		for _, global := range setting.Spec.Rules {
			if !matchesOutboundSubject(global.Subjects, user, groups) {
				continue
			}

			for _, rule := range global.ClusterResources {
				if !matchesOutboundResource(gvk, rule) || !rule.AllowsOperation(op) {
					continue
				}

				if setting.Spec.Cluster == nil {
					if rule.Selector != nil && (len(rule.Selector.MatchLabels) > 0 || len(rule.Selector.MatchExpressions) > 0) {
						local = true
					}

					continue
				}

				ref := outbound.Reference(setting)
				if selected != nil && ref != selectedRef {
					return nil, apierrors.NewConflict(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, "", errOutboundConflict)
				}

				selected, selectedRef = setting, ref
				if !checked {
					candidate, lookupErr := n.outbound.Lookup(setting)
					if lookupErr != nil {
						unavailable = lookupErr
					} else {
						endpoint = candidate
					}

					checked = true
				}
			}
		}
	}

	if selected == nil {
		return nil, nil
	}

	if local {
		return nil, apierrors.NewConflict(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, "", errOutboundConflict)
	}

	if unavailable != nil {
		return nil, apierrors.NewServiceUnavailable(unavailable.Error())
	}

	_, resource, found := endpoint.Resource(gvk.Group, gvk.Version, gvk.Kind)
	if !found {
		_, resource, found = endpoint.Resource(gvk.Group, "*", gvk.Kind)
	}

	if !found || resource.Namespaced {
		return nil, apierrors.NewServiceUnavailable("outbound route is not a discovered cluster-scoped resource")
	}

	return endpoint, nil
}

func writeOutboundError(w http.ResponseWriter, err error) {
	status := metav1.Status{Kind: outboundStatusKind, APIVersion: metav1.SchemeGroupVersion.Version, Status: metav1.StatusFailure, Code: http.StatusInternalServerError, Reason: metav1.StatusReasonInternalError, Message: "outbound request failed"}
	if typed, ok := err.(apierrors.APIStatus); ok {
		status = typed.Status()
		status.Kind = outboundStatusKind
		status.APIVersion = metav1.SchemeGroupVersion.Version
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(int(status.Code))

	if err := json.NewEncoder(w).Encode(status); err != nil {
		return
	}
}
