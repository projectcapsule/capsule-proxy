// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"
)

// Only use forwarded addresses from explicitly configured proxies. Walk the
// chain from the immediate peer to the first address outside that trust boundary.
func (a *Auditor) addresses(r *http.Request) (string, string) {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}

	ip := net.ParseIP(peer)
	if ip == nil {
		return "", ""
	}

	chain := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for _, c := range slices.Backward(chain) {
		trusted := false

		for _, cidr := range a.trustedProxies {
			if cidr.Contains(ip) {
				trusted = true

				break
			}
		}

		if !trusted {
			return peer, ip.String()
		}

		ip = net.ParseIP(strings.TrimSpace(c))
		if ip == nil {
			return peer, ""
		}
	}

	return peer, ip.String()
}

func (s *state) uri(raw string) string {
	path, query, hasQuery := strings.Cut(raw, "?")
	// Connect and proxy subresources can carry arbitrary paths and credentials.
	if s.info.Subresource == proxyVerb || s.info.Verb == proxyVerb {
		s.redacted = true

		return "[redacted]"
	}

	if hasQuery {
		pairs := strings.Split(query, "&")
		for i, pair := range pairs {
			key, _, _ := strings.Cut(pair, "=")

			name, err := url.QueryUnescape(key)
			if err == nil && !strings.Contains(pair, ";") {
				switch name {
				case "labelSelector", "fieldSelector", "limit", "continue",
					"resourceVersion", "resourceVersionMatch", watchVerb, "allowWatchBookmarks", "sendInitialEvents",
					"timeoutSeconds", "timeout", "dryRun", "fieldManager", "fieldValidation", "force", "pretty":
					continue
				}
			}

			s.redacted = true
			pairs[i] = key + "=[redacted]"
		}

		path += "?" + strings.Join(pairs, "&")
	}

	const maxURIBytes = 8192
	if len(path) > maxURIBytes {
		s.truncated = true

		path = path[:maxURIBytes]
		for len(path) > 0 && !utf8.ValidString(path) {
			path = path[:len(path)-1]
		}
	}

	return path
}
