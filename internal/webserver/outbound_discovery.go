// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package webserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubeversion "k8s.io/apimachinery/pkg/version"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
	"github.com/projectcapsule/capsule-proxy/internal/modules/clusterscoped"
	"github.com/projectcapsule/capsule-proxy/internal/outbound"
	req "github.com/projectcapsule/capsule-proxy/internal/request"
	"github.com/projectcapsule/capsule-proxy/internal/webserver/middleware"
)

const discoveryGroupKind = "APIGroup"

type discoveryReviews []client.Writer

func (writers discoveryReviews) Create(ctx context.Context, obj client.Object, options ...client.CreateOption) error {
	for _, writer := range writers {
		review, ok := obj.(*authorizationv1.SubjectAccessReview)
		if !ok {
			return errors.New("outbound reviewer requires a SubjectAccessReview")
		}

		candidate := review.DeepCopy()
		if err := writer.Create(ctx, candidate, options...); err != nil {
			return err
		}

		review.Status = candidate.Status
		if !review.Status.Allowed {
			return nil
		}
	}

	return nil
}

// discoveryReviews only intercepts Create(SAR); the embedded writer satisfies the
// rest of the existing review interface without introducing another authorizer.
type discoveryReviewWriter struct {
	client.Writer

	reviewers discoveryReviews
}

func (w discoveryReviewWriter) Create(ctx context.Context, obj client.Object, options ...client.CreateOption) error {
	return w.reviewers.Create(ctx, obj, options...)
}

func discoveryPath(path string) (string, string, bool) {
	p := strings.Split(strings.Trim(path, "/"), "/")
	if p[0] == "api" {
		if len(p) == 1 {
			return "", "", true
		}

		if len(p) == 2 {
			return "", p[1], true
		}
	}

	if p[0] == "apis" {
		if len(p) == 1 {
			return "*", "", true
		}

		if len(p) == 2 {
			return p[1], "", true
		}

		if len(p) == 3 {
			return p[1], p[2], true
		}
	}

	return "", "", false
}

func (n *kubeFilter) outboundDiscovery(next http.Handler, w http.ResponseWriter, r *http.Request) {
	group, version, discovery := discoveryPath(r.URL.Path)
	if !discovery || r.Method != http.MethodGet || !n.outbound.HasDestinations() {
		next.ServeHTTP(w, r)

		return
	}

	resources := map[schema.GroupVersionResource]metav1.APIResource{}

	resolved, user, groups, err := req.ResolveUserAndGroupsAtTarget(r, n.authTypes, n.usernameClaimField, n.writer, n.ignoredImpersonationGroups, n.impersonationGroupsRegexp, n.skipImpersonationReview, n.xfcc_header, func(user string, groups []string) (client.Writer, error) {
		if n.ignoredUsernames.Has(user) || slices.ContainsFunc(groups, n.ignoredUserGroups.Has) {
			return nil, nil
		}

		var (
			reviewers discoveryReviews
			lookupErr error
		)

		resources, reviewers, lookupErr = n.outboundDiscoveryResources(r.Context(), user, groups, group, version)
		if lookupErr != nil {
			return nil, lookupErr
		}

		if len(reviewers) == 0 {
			return nil, nil
		}

		return discoveryReviewWriter{Writer: n.writer, reviewers: reviewers}, nil
	})
	if err != nil {
		n.handleResolveUserAndGroupsError(w, err)

		return
	}

	if len(resources) == 0 {
		next.ServeHTTP(w, resolved)

		return
	}

	if n.requireCapsuleUser {
		_, capsuleIdentity, err := middleware.ResolveCapsuleIdentity(resolved, user, groups, n.managerReader)
		if err != nil {
			writeOutboundError(w, apierrors.NewInternalError(err))

			return
		}

		if !capsuleIdentity {
			writeOutboundError(w, apierrors.NewForbidden(schema.GroupResource{Resource: "discovery"}, "", nil))

			return
		}
	}
	// Only discovery metadata is merged. Resource bodies and streams are always
	// forwarded directly. Native discovery contributes its normal local resources.
	local := resolved.Clone(resolved.Context())
	req.SanitizeImpersonationHeaders(local)
	local.Header.Del("Impersonate-Uid")
	local.Header.Set("Authorization", "Bearer "+n.BearerToken())
	local.Header.Set("Accept", "application/json")

	recorder := httptest.NewRecorder()
	n.reverseProxy.ServeHTTP(recorder, local)

	if (recorder.Code != http.StatusOK && recorder.Code != http.StatusNotFound) || (recorder.Code == http.StatusOK && !json.Valid(recorder.Body.Bytes())) {
		for key, values := range recorder.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}

		w.WriteHeader(recorder.Code)
		_, _ = w.Write(recorder.Body.Bytes())

		return
	}

	response := mergeOutboundDiscovery(group, version, recorder.Code, recorder.Body.Bytes(), resources)

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(response); err != nil {
		n.log.Error(err, "cannot write outbound discovery response")
	}
}

func addDiscoveryVersion(group metav1.APIGroup, name, version string) metav1.APIGroup {
	group.Name = name

	group.Kind, group.APIVersion = discoveryGroupKind, metav1.SchemeGroupVersion.Version
	for _, value := range group.Versions {
		if value.Version == version {
			return group
		}
	}

	value := metav1.GroupVersionForDiscovery{GroupVersion: name + "/" + version, Version: version}

	group.Versions = append(group.Versions, value)
	if group.PreferredVersion.Version == "" {
		group.PreferredVersion = value
	}

	return group
}

func (n *kubeFilter) outboundDiscoveryResources(ctx context.Context, user string, groups []string, group, version string) (map[schema.GroupVersionResource]metav1.APIResource, discoveryReviews, error) {
	resources := map[schema.GroupVersionResource]metav1.APIResource{}

	settings, err := n.outboundSettings(ctx, user, groups)
	if err != nil {
		return nil, nil, err
	}

	var reviewers discoveryReviews

	seen := map[outbound.SecretReference]bool{}
	snapshots := map[*outbound.Endpoint]map[schema.GroupVersionResource]metav1.APIResource{}

	for i := range settings {
		setting := &settings[i]
		if setting.Spec.Cluster == nil {
			continue
		}

		endpoint, lookupErr := n.outbound.Lookup(setting)
		if lookupErr != nil {
			continue
		}

		snapshot := snapshots[endpoint]
		if snapshot == nil {
			snapshot = endpoint.Resources()
			snapshots[endpoint] = snapshot
		}

		used := addSettingDiscoveryResources(setting, user, groups, group, version, snapshot, resources)

		ref := outbound.Reference(setting)
		if used && !seen[ref] {
			seen[ref] = true

			reviewers = append(reviewers, endpoint.Reviewer)
		}
	}

	return resources, reviewers, nil
}

func addSettingDiscoveryResources(setting *v1beta1.GlobalProxySettings, user string, groups []string, group, version string, snapshot, resources map[schema.GroupVersionResource]metav1.APIResource) bool {
	used := false

	for _, grant := range setting.Spec.Rules {
		if !matchesOutboundSubject(grant.Subjects, user, groups) {
			continue
		}

		for gvr, resource := range snapshot {
			if resource.Namespaced || (group != "*" && group != gvr.Group) || (version != "" && version != gvr.Version) {
				continue
			}

			verbs := discoveredOutboundVerbs(grant.ClusterResources, gvr, resource.Verbs)
			if len(verbs) == 0 {
				continue
			}

			if previous, ok := resources[gvr]; ok {
				for _, verb := range previous.Verbs {
					if !slices.Contains(verbs, verb) {
						verbs = append(verbs, verb)
					}
				}
			}

			resource.Verbs = verbs
			resources[gvr] = resource
			used = true
		}
	}

	return used
}

func discoveredOutboundVerbs(rules []v1beta1.ClusterResource, gvr schema.GroupVersionResource, available metav1.Verbs) metav1.Verbs {
	var verbs metav1.Verbs

	for _, rule := range rules {
		if !clusterscoped.MatchesResource(&schema.GroupVersionKind{Group: gvr.Group, Version: gvr.Version, Kind: gvr.Resource}, rule) {
			continue
		}

		for _, verb := range available {
			if operation, ok := outbound.Operation(verb); ok && rule.AllowsOperation(operation) && !slices.Contains(verbs, verb) {
				verbs = append(verbs, verb)
			}
		}
	}

	return verbs
}

func mergeOutboundDiscovery(group, version string, nativeStatus int, nativeBody []byte, resources map[schema.GroupVersionResource]metav1.APIResource) any {
	var response any
	// A remote-only group needs a deterministic preferred version. Preserve an
	// existing local preference; otherwise use Kubernetes' version priority.
	versions := make([]schema.GroupVersionResource, 0, len(resources))
	for gvr := range resources {
		versions = append(versions, gvr)
	}

	sort.Slice(versions, func(i, j int) bool {
		if versions[i].Group != versions[j].Group {
			return versions[i].Group < versions[j].Group
		}

		return kubeversion.CompareKubeAwareVersionStrings(versions[i].Version, versions[j].Version) > 0
	})

	switch {
	case version != "":
		list := metav1.APIResourceList{APIVersion: metav1.SchemeGroupVersion.Version, Kind: "APIResourceList", GroupVersion: version}
		if group != "" {
			list.GroupVersion = group + "/" + version
		}

		if nativeStatus == http.StatusOK {
			_ = json.Unmarshal(nativeBody, &list)
		}

		byName := map[string]metav1.APIResource{}
		for _, resource := range list.APIResources {
			byName[resource.Name] = resource
		}

		for gvr, resource := range resources {
			if gvr.Group == group && gvr.Version == version {
				byName[resource.Name] = resource
			}
		}

		list.APIResources = nil
		for _, resource := range byName {
			list.APIResources = append(list.APIResources, resource)
		}

		sort.Slice(list.APIResources, func(i, j int) bool { return list.APIResources[i].Name < list.APIResources[j].Name })
		response = list
	case group == "*":
		list := metav1.APIGroupList{APIVersion: metav1.SchemeGroupVersion.Version, Kind: "APIGroupList"}
		if nativeStatus == http.StatusOK {
			_ = json.Unmarshal(nativeBody, &list)
		}

		groups := map[string]metav1.APIGroup{}
		for _, value := range list.Groups {
			groups[value.Name] = value
		}

		for _, gvr := range versions {
			if gvr.Group != "" {
				groups[gvr.Group] = addDiscoveryVersion(groups[gvr.Group], gvr.Group, gvr.Version)
			}
		}

		list.Groups = nil
		for _, value := range groups {
			list.Groups = append(list.Groups, value)
		}

		sort.Slice(list.Groups, func(i, j int) bool { return list.Groups[i].Name < list.Groups[j].Name })
		response = list
	case group == "":
		list := metav1.APIVersions{APIVersion: metav1.SchemeGroupVersion.Version, Kind: "APIVersions"}
		if nativeStatus == http.StatusOK {
			_ = json.Unmarshal(nativeBody, &list)
		}

		for _, gvr := range versions {
			if gvr.Group == "" && !slices.Contains(list.Versions, gvr.Version) {
				list.Versions = append(list.Versions, gvr.Version)
			}
		}

		response = list
	default:
		list := metav1.APIGroup{APIVersion: metav1.SchemeGroupVersion.Version, Kind: discoveryGroupKind, Name: group}
		if nativeStatus == http.StatusOK {
			_ = json.Unmarshal(nativeBody, &list)
		}

		for _, gvr := range versions {
			if gvr.Group == group {
				list = addDiscoveryVersion(list, group, gvr.Version)
			}
		}

		response = list
	}

	return response
}
