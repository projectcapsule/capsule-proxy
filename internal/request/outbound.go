// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package request

import (
	"context"
	nethttp "net/http"
	"regexp"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ResolveUserAndGroupsAtTarget authenticates locally once. The target callback
// selects an impersonation-review authority from the proposed effective identity;
// that proposal is never published or forwarded before its reviews succeed.
//
//nolint:contextcheck // Authentication and reviews inherit the original HTTP request context.
func ResolveUserAndGroupsAtTarget(r *nethttp.Request, authTypes []AuthType, claim string, writer client.Writer, ignored []string, filter *regexp.Regexp, skip bool, xfcc string, target func(string, []string) (client.Writer, error)) (*nethttp.Request, string, []string, error) {
	identity := http{Request: r, authTypes: authTypes, usernameClaimField: claim, client: writer, ignoredImpersonationGroups: ignored, impersonationGroupsRegexp: filter, skipImpersonationReview: skip, xfcc_header: xfcc}

	user, groups, err := identity.authenticate()
	if err != nil {
		return r, "", nil, err
	}

	proposal := identity
	proposal.skipImpersonationReview = true

	proposedUser, proposedGroups, err := proposal.impersonate(user, groups)
	if err != nil {
		return r, "", nil, err
	}

	reviewer, err := target(proposedUser, proposedGroups)
	if err != nil {
		return r, "", nil, err
	}

	if reviewer != nil {
		identity.client = reviewer
	}

	resolvedUser, resolvedGroups, err := identity.impersonate(user, groups)
	if err != nil {
		return r, "", nil, err
	}

	ctx := context.WithValue(r.Context(), userAndGroupsContextKey{}, userAndGroupsContextValue{username: resolvedUser, groups: resolvedGroups})

	return r.WithContext(ctx), resolvedUser, resolvedGroups, nil
}
