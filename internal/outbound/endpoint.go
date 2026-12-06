// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package outbound

import (
	"context"
	"errors"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/internal/request"
)

const ProbeInterval = 30 * time.Second

// Endpoint owns one reusable transport, review client, and discovery snapshot.
// The kubeconfig's identity authenticates the connection, never the end user.
type Endpoint struct {
	Proxy      *httputil.ReverseProxy
	Reviewer   client.Writer
	config     *rest.Config
	httpClient *http.Client
	probeMu    sync.Mutex
	mu         sync.RWMutex
	lastProbe  time.Time
	probeError error
	resources  map[schema.GroupVersionResource]metav1.APIResource
	preferred  map[schema.GroupResource]schema.GroupVersionResource
	byName     map[string][]schema.GroupVersionResource
}

func NewEndpoint(data []byte, qps float32, burst int) (*Endpoint, error) {
	loaded, err := clientcmd.Load(data)
	if err != nil {
		return nil, errors.New("invalid kubeconfig data")
	}

	current := loaded.Contexts[loaded.CurrentContext]
	if current == nil {
		return nil, errors.New("kubeconfig current-context is missing")
	}

	auth := loaded.AuthInfos[current.AuthInfo]

	cluster := loaded.Clusters[current.Cluster]
	if auth == nil || cluster == nil {
		return nil, errors.New("kubeconfig context must reference a cluster and credentials")
	}

	if auth.Exec != nil || auth.AuthProvider != nil || auth.TokenFile != "" || auth.ClientCertificate != "" || auth.ClientKey != "" || cluster.CertificateAuthority != "" {
		return nil, errors.New("kubeconfig must use inline credentials and CA data; plugins and file references are unsupported")
	}

	if auth.Impersonate != "" || auth.ImpersonateUID != "" || len(auth.ImpersonateGroups) > 0 || len(auth.ImpersonateUserExtra) > 0 {
		return nil, errors.New("kubeconfig must not contain impersonation settings")
	}

	if auth.Token == "" && len(auth.ClientCertificateData) == 0 {
		return nil, errors.New("kubeconfig requires an inline token or client certificate")
	}

	config, err := clientcmd.RESTConfigFromKubeConfig(data)
	if err != nil {
		return nil, errors.New("invalid kubeconfig configuration")
	}

	target, err := url.Parse(config.Host)
	if err != nil || target.Scheme != "https" || target.Host == "" || target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		return nil, errors.New("kubeconfig server must be an HTTPS URL without user info, query, or fragment")
	}

	config.QPS, config.Burst = qps, burst
	config.Timeout = 0 // Watches and streaming requests use their caller's context.

	httpClient, err := rest.HTTPClientFor(config)
	if err != nil {
		return nil, errors.New("cannot configure outbound TLS transport")
	}

	scheme := runtime.NewScheme()
	if err = authorizationv1.AddToScheme(scheme); err != nil {
		return nil, err
	}

	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{authorizationv1.SchemeGroupVersion})
	mapper.Add(authorizationv1.SchemeGroupVersion.WithKind("SubjectAccessReview"), meta.RESTScopeRoot)

	reviewer, err := client.New(config, client.Options{HTTPClient: httpClient, Scheme: scheme, Mapper: mapper})
	if err != nil {
		return nil, errors.New("cannot configure outbound impersonation reviews")
	}

	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		r.Out.URL.RawQuery = r.In.URL.RawQuery
		r.SetXForwarded()
	}}
	proxy.Transport = httpClient.Transport
	proxy.FlushInterval = 100 * time.Millisecond
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"BadGateway","code":502,"message":"outbound Kubernetes API request failed"}`))
	}

	return &Endpoint{Proxy: proxy, Reviewer: reviewer, config: config, httpClient: httpClient}, nil
}

func (e *Endpoint) CloseIdleConnections() { utilnet.CloseIdleConnectionsFor(e.httpClient.Transport) }

//nolint:containedctx // Discovery has context-less methods; this transport lives for one bounded probe.
type probeTransport struct {
	base http.RoundTripper
	ctx  context.Context
}

func (t probeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.base.RoundTrip(r.Clone(t.ctx))
}

// Refresh is reconciliation work, shared by all settings using these credentials.
// Every discovery request inherits the bounded manager context, including retries.
func (e *Endpoint) Refresh(ctx context.Context) error {
	e.probeMu.Lock()
	defer e.probeMu.Unlock()

	e.mu.RLock()
	last, previous := e.lastProbe, e.probeError
	e.mu.RUnlock()

	if !last.IsZero() && time.Since(last) < ProbeInterval {
		return previous
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	httpClient := *e.httpClient
	httpClient.Transport = probeTransport{base: e.httpClient.Transport, ctx: ctx}
	dc, err := discovery.NewDiscoveryClientForConfigAndClient(e.config, &httpClient)

	var (
		groups []*metav1.APIGroup
		lists  []*metav1.APIResourceList
	)

	if err == nil {
		_, err = dc.ServerVersion()
		if err == nil {
			groups, lists, err = dc.ServerGroupsAndResources()
		}
	}

	if discovery.IsGroupDiscoveryFailedError(err) && len(lists) > 0 {
		err = nil
	}

	resources := map[schema.GroupVersionResource]metav1.APIResource{}
	preferred := map[schema.GroupResource]schema.GroupVersionResource{}
	preferredVersions := map[string]string{}
	byName := map[string][]schema.GroupVersionResource{}

	for _, group := range groups {
		preferredVersions[group.Name] = group.PreferredVersion.Version
	}

	for _, list := range lists {
		gv, parseErr := schema.ParseGroupVersion(list.GroupVersion)
		if parseErr != nil {
			continue
		}

		for _, resource := range list.APIResources {
			gvr := gv.WithResource(resource.Name)
			resources[gvr] = resource

			byName[gvr.Resource] = append(byName[gvr.Resource], gvr)
			if _, ok := preferred[gvr.GroupResource()]; !ok || preferredVersions[gv.Group] == gv.Version {
				preferred[gvr.GroupResource()] = gvr
			}
		}
	}

	if err == nil && len(resources) == 0 {
		err = errors.New("outbound API discovery returned no resources")
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	e.lastProbe = time.Now()
	if err != nil {
		e.probeError = errors.New("outbound Kubernetes API connection or discovery failed")

		return e.probeError
	}

	e.resources, e.preferred, e.probeError = resources, preferred, nil
	e.byName = byName

	return nil
}

type ResourceInfo struct {
	Kind       string
	Namespaced bool
}

type DiscoveredResource struct {
	GVR      schema.GroupVersionResource
	Resource metav1.APIResource
}

func (e *Endpoint) Candidates(name string) []DiscoveredResource {
	e.mu.RLock()
	defer e.mu.RUnlock()

	result := make([]DiscoveredResource, 0, len(e.byName[name]))
	for _, gvr := range e.byName[name] {
		resource := e.resources[gvr]
		result = append(result, DiscoveredResource{GVR: gvr, Resource: *resource.DeepCopy()})
	}

	return result
}

func (e *Endpoint) Resource(group, version, name string) (schema.GroupVersionResource, ResourceInfo, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	gvr := schema.GroupVersionResource{Group: group, Version: version, Resource: name}
	if version == "" || version == "*" {
		gvr = e.preferred[schema.GroupResource{Group: group, Resource: name}]
	}

	resource, ok := e.resources[gvr]

	return gvr, ResourceInfo{Kind: resource.Kind, Namespaced: resource.Namespaced}, ok
}

func (e *Endpoint) Resources() map[schema.GroupVersionResource]metav1.APIResource {
	e.mu.RLock()
	defer e.mu.RUnlock()

	result := make(map[schema.GroupVersionResource]metav1.APIResource, len(e.resources))
	for key, value := range e.resources {
		result[key] = *value.DeepCopy()
	}

	return result
}

func (e *Endpoint) Ready() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()

	return !e.lastProbe.IsZero() && e.probeError == nil
}

// Serve preserves native Kubernetes responses and streams under the resolved user.
func (e *Endpoint) Serve(w http.ResponseWriter, r *http.Request, username string, groups []string) {
	request.SanitizeImpersonationHeaders(r)
	r.Header.Del(authenticationv1.ImpersonateUIDHeader)
	r.Header.Del("Authorization")
	// Browser WebSocket authentication is another representation of the local
	// bearer token. Preserve the stream protocols, but never send that token out.
	if values := r.Header.Values("Sec-WebSocket-Protocol"); len(values) > 0 {
		var protocols []string

		for _, value := range values {
			for protocol := range strings.SplitSeq(value, ",") {
				protocol = strings.TrimSpace(protocol)
				if !strings.HasPrefix(protocol, "base64url.bearer.authorization.k8s.io.") {
					protocols = append(protocols, protocol)
				}
			}
		}

		r.Header.Del("Sec-WebSocket-Protocol")

		if len(protocols) > 0 {
			r.Header.Set("Sec-WebSocket-Protocol", strings.Join(protocols, ", "))
		}
	}

	r.Header.Set(authenticationv1.ImpersonateUserHeader, username)

	for _, group := range groups {
		r.Header.Add(authenticationv1.ImpersonateGroupHeader, group)
	}

	e.Proxy.ServeHTTP(w, r)
}
