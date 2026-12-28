// Copyright 2020-2025 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package webserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/textproto"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/mux"
	pkgerrors "github.com/pkg/errors"
	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"
	"golang.org/x/net/http/httpguts"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/client-go/discovery"
	"k8s.io/component-base/featuregate"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
	"github.com/projectcapsule/capsule-proxy/internal/authorization"
	"github.com/projectcapsule/capsule-proxy/internal/controllers"
	"github.com/projectcapsule/capsule-proxy/internal/features"
	"github.com/projectcapsule/capsule-proxy/internal/indexer"
	"github.com/projectcapsule/capsule-proxy/internal/modules"
	"github.com/projectcapsule/capsule-proxy/internal/modules/clusterscoped"
	moderrors "github.com/projectcapsule/capsule-proxy/internal/modules/errors"
	"github.com/projectcapsule/capsule-proxy/internal/modules/ingressclass"
	"github.com/projectcapsule/capsule-proxy/internal/modules/metric"
	"github.com/projectcapsule/capsule-proxy/internal/modules/namespace"
	"github.com/projectcapsule/capsule-proxy/internal/modules/namespaced"
	"github.com/projectcapsule/capsule-proxy/internal/modules/node"
	"github.com/projectcapsule/capsule-proxy/internal/modules/persistentvolume"
	"github.com/projectcapsule/capsule-proxy/internal/modules/priorityclass"
	"github.com/projectcapsule/capsule-proxy/internal/modules/runtimeclass"
	"github.com/projectcapsule/capsule-proxy/internal/modules/storageclass"
	"github.com/projectcapsule/capsule-proxy/internal/modules/tenants"
	"github.com/projectcapsule/capsule-proxy/internal/options"
	req "github.com/projectcapsule/capsule-proxy/internal/request"
	"github.com/projectcapsule/capsule-proxy/internal/tenant"
	proxytypes "github.com/projectcapsule/capsule-proxy/internal/types"
	"github.com/projectcapsule/capsule-proxy/internal/utils"
	"github.com/projectcapsule/capsule-proxy/internal/webserver/audit"
	server "github.com/projectcapsule/capsule-proxy/internal/webserver/errors"
	"github.com/projectcapsule/capsule-proxy/internal/webserver/middleware"
	"github.com/projectcapsule/capsule-proxy/internal/webserver/namespacegate"
)

const (
	bearerTokenReloadRetryDelay = time.Minute
	readinessProbeTimeout       = 5 * time.Second
	resourceNameVar             = "name"
)

func NewKubeFilter(
	opts options.ListenerOpts,
	srv options.ServerOptions,
	gates featuregate.FeatureGate,
	rbReflector *controllers.RoleBindingReflector,
	clientOverride client.Reader,
	mgr ctrl.Manager,
	auditor *audit.Auditor,
) (Filter, error) {
	reverseProxy := httputil.NewSingleHostReverseProxy(opts.KubernetesControlPlaneURL())
	reverseProxy.FlushInterval = time.Millisecond * 100

	reverseProxyTransport, err := opts.ReverseProxyTransport()
	if err != nil {
		return nil, pkgerrors.Wrap(err, "cannot create transport for reverse proxy")
	}

	reverseProxy.Transport = reverseProxyTransport
	if auditor != nil {
		reverseProxy.Transport = auditor.Transport(reverseProxyTransport)
	}

	scheme := runtime.NewScheme()
	protoEncoder := protobuf.NewSerializer(scheme, scheme)

	err = corev1.AddToScheme(scheme)
	if err != nil {
		return nil, pkgerrors.Wrap(err, "cannot add corev1 to scheme")
	}

	err = authorizationv1.AddToScheme(scheme)
	if err != nil {
		return nil, pkgerrors.Wrap(err, "cannot add authorizationv1 to scheme")
	}

	codecFactory := serializer.NewCodecFactory(scheme)
	universalDecoder := codecFactory.UniversalDeserializer()

	namespaceResponseGate := namespacegate.New(
		mgr.GetAPIReader(),
		ctrl.Log.WithName("proxy").WithName("namespace_gate"),
	)
	reverseProxy.ModifyResponse = namespaceResponseGate.ModifyResponse

	return &kubeFilter{
		auditor:                    auditor,
		mgr:                        mgr,
		gates:                      gates,
		reader:                     clientOverride,
		writer:                     mgr.GetClient(),
		managerReader:              mgr.GetClient(),
		requireCapsuleUser:         opts.RequireCapsuleUser(),
		capsuleAvailable:           opts.CapsuleAvailable(),
		allowedPaths:               sets.New(opts.AllowedPaths()...),
		publicPaths:                sets.New(opts.PublicPaths()...),
		authTypes:                  opts.AuthTypes(),
		ignoredUserGroups:          sets.New(opts.IgnoredGroupNames()...),
		ignoredUsernames:           sets.New(opts.IgnoredUsernames()...),
		ignoredImpersonationGroups: opts.IgnoredImpersonationsGroups(),
		impersonationGroupsRegexp:  opts.ImpersonationGroupsRegexp(),
		skipImpersonationReview:    opts.SkipImpersonationReview(),
		reverseProxy:               reverseProxy,
		bearerTokenFile:            opts.BearerTokenFile(),
		bearerToken:                opts.BearerToken(),
		bearerTokenExpirationTime:  bearerExpirationTime(opts.BearerToken()),
		usernameClaimField:         opts.PreferredUsernameClaim(),
		serverOptions:              srv,
		readinessClient:            newReadinessClient(),
		log:                        ctrl.Log.WithName("proxy"),
		roleBindingsReflector:      rbReflector,
		protoEncoder:               protoEncoder,
		universalDecoder:           universalDecoder,
		scheme:                     scheme,
		trustedProxyCIDRs:          opts.TrustedProxyCIDRs(),
		xfcc_header:                opts.XFCCHeader(),
		clientCAs:                  srv.GetCertificateAuthorityPool(),
	}, nil
}

type kubeFilter struct {
	auditor                    *audit.Auditor
	mgr                        ctrl.Manager
	allowedPaths               sets.Set[string]
	publicPaths                sets.Set[string]
	authTypes                  []req.AuthType
	ignoredUserGroups          sets.Set[string]
	ignoredUsernames           sets.Set[string]
	ignoredImpersonationGroups []string
	impersonationGroupsRegexp  *regexp.Regexp
	skipImpersonationReview    bool
	reverseProxy               *httputil.ReverseProxy
	bearerToken                string
	bearerTokenFile            string
	bearerTokenExpirationTime  time.Time
	usernameClaimField         string
	serverOptions              options.ServerOptions
	readinessClient            *http.Client
	log                        logr.Logger
	roleBindingsReflector      *controllers.RoleBindingReflector
	gates                      featuregate.FeatureGate
	xfcc_header                string
	clientCAs                  *x509.CertPool
	trustedProxyCIDRs          []*net.IPNet

	managerReader, reader client.Reader
	requireCapsuleUser    bool
	capsuleAvailable      bool
	writer                client.Writer
	protoEncoder          *protobuf.Serializer
	universalDecoder      runtime.Decoder
	scheme                *runtime.Scheme

	// namespacedResources holds the set of proxied namespaced resources (keyed
	// via authorization.NamespacedResourceKey) for which capsule-proxy serves
	// cross-namespace (`-A`) list/watch queries. It is used to advertise that
	// capability through the self review (auth review) APIs.
	namespacedResources  sets.Set[string]
	clusterResources     []schema.GroupVersionResource
	clusterResourceKinds map[schema.GroupVersionResource]schema.GroupVersionKind
	// Reuse the registered namespace GET module for named self-reviews.
	namespaceGetModule namespace.GetModule
}

// NeedLeaderElection starts the proxy (webserver) independently of controller manager
// This allows distributing the load among all pods, even if they are not leaders.
func (n *kubeFilter) NeedLeaderElection() bool {
	return false
}

//nolint:funlen
func (n *kubeFilter) Start(ctx context.Context) error {
	defer n.readinessClient.CloseIdleConnections()

	r := mux.NewRouter()
	r.Use(n.recoveryMiddleware)

	r.Path("/_healthz").Subrouter().HandleFunc("", func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("ok"))
	})

	root := r.PathPrefix("").Subrouter()
	n.registerModules(root)
	n.registerRootMiddlewares(root)
	root.PathPrefix("/").HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		n.impersonateHandler(writer, request)
	})

	var handler http.Handler = r
	if n.auditor != nil {
		handler = n.auditor.Handler(r)
	}

	// cert-watcher integration:
	// extracting the GetCertificate function for hot reload upon certificate update.
	// This will be used only if the proxy is set to bare TLS mode.
	var getCertificateFn func(*tls.ClientHelloInfo) (*tls.Certificate, error)

	if n.serverOptions.IsListeningTLS() {
		watcher, watcherErr := certwatcher.New(n.serverOptions.TLSCertificatePath(), n.serverOptions.TLSCertificateKeyPath())
		if watcherErr != nil {
			return fmt.Errorf("cannot create certificate watcher: %w", watcherErr)
		}

		getCertificateFn = watcher.GetCertificate

		go func() {
			if startErr := watcher.Start(ctx); startErr != nil {
				panic(fmt.Errorf("cannot start certificate watcher: %w", startErr))
			}
		}()
	}

	var srv *http.Server

	go func() {
		var err error

		addr := fmt.Sprintf("0.0.0.0:%d", n.serverOptions.ListeningPort())

		if n.serverOptions.IsListeningTLS() {
			tlsConfig := &tls.Config{
				ClientCAs:      n.serverOptions.GetCertificateAuthorityPool(),
				GetCertificate: getCertificateFn,
				MinVersion:     tls.VersionTLS12,
			}

			if slices.Contains(n.authTypes, req.TLSCertificate) {
				tlsConfig.ClientAuth = tls.VerifyClientCertIfGiven
			}

			srv = &http.Server{
				Handler:           handler,
				Addr:              addr,
				TLSConfig:         tlsConfig,
				ReadHeaderTimeout: 5 * time.Second,
			}

			ln, lnErr := tls.Listen("tcp", addr, tlsConfig)
			if lnErr != nil {
				panic("cannot create listener: " + lnErr.Error())
			}

			err = srv.Serve(ln)
		} else {
			srv = &http.Server{
				Handler:           handler,
				Addr:              addr,
				ReadHeaderTimeout: 5 * time.Second,
			}

			err = srv.ListenAndServe()
		}

		if err != nil {
			panic(err)
		}
	}()

	<-ctx.Done()

	return srv.Shutdown(ctx)
}

func (n *kubeFilter) LivenessProbe(*http.Request) error {
	return nil
}

func newReadinessClient() *http.Client {
	return &http.Client{
		Timeout: readinessProbeTimeout,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{Timeout: readinessProbeTimeout}).DialContext,
			TLSClientConfig: &tls.Config{
				// The probe connects only to this proxy's loopback listener.
				//nolint:gosec
				InsecureSkipVerify: true,
			},
			TLSHandshakeTimeout: readinessProbeTimeout,
			MaxIdleConns:        2,
			MaxIdleConnsPerHost: 2,
			MaxConnsPerHost:     2,
			IdleConnTimeout:     30 * time.Second,
		},
	}
}

func (n *kubeFilter) ReadinessProbe(req *http.Request) (err error) {
	scheme := "http"

	if n.serverOptions.IsListeningTLS() {
		scheme = "https"
	}

	url := fmt.Sprintf("%s://localhost:%d/_healthz", scheme, n.serverOptions.ListeningPort())

	var r *http.Request

	if r, err = http.NewRequestWithContext(req.Context(), http.MethodGet, url, nil); err != nil {
		return pkgerrors.Wrap(err, "cannot create request")
	}

	var resp *http.Response

	if resp, err = n.readinessClient.Do(r); err != nil {
		return pkgerrors.Wrap(err, "cannot make local _healthz request")
	}

	defer func() {
		_ = resp.Body.Close()
	}()

	if sc := resp.StatusCode; sc != 200 {
		return fmt.Errorf("returned status code from _healthz is %d, expected 200", sc)
	}

	// Read to EOF before closing so the shared transport can reuse the connection
	// on every supported Go version, rather than relying on asynchronous draining.
	if _, err = io.Copy(io.Discard, resp.Body); err != nil {
		return pkgerrors.Wrap(err, "cannot read local _healthz response")
	}

	return nil
}

func (n *kubeFilter) BearerToken() string {
	if n.bearerTokenFile == "" {
		return n.bearerToken
	}

	if time.Now().After(n.bearerTokenExpirationTime) {
		n.log.V(5).Info("Token expired. Reading new token from file", "token file", n.bearerTokenFile)

		token, err := os.ReadFile(n.bearerTokenFile)
		if err != nil {
			n.bearerTokenExpirationTime = time.Now().Add(bearerTokenReloadRetryDelay)
			n.log.Error(err, "cannot read bearer token from file", "token file", n.bearerTokenFile)

			return n.bearerToken
		}

		n.bearerToken = string(token)
		n.bearerTokenExpirationTime = bearerExpirationTime(n.bearerToken)
	}

	return n.bearerToken
}

func (n *kubeFilter) registerRootMiddlewares(root *mux.Router) {
	root.Use(
		middleware.RequireTrustedSourceMiddleware(n.log, n.trustedProxyCIDRs),
		middleware.CheckPaths(n.log, n.publicPaths, n.reverseProxy.ServeHTTP),
		n.authorizationMiddleware,
		n.reverseProxyMiddleware,
		middleware.LoggerMiddleware(n.log),
		middleware.CheckPaths(n.log, n.allowedPaths, n.impersonateHandler),
		middleware.CheckJWTMiddleware(n.writer),
	)
}

func (n *kubeFilter) reverseProxyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		response := middleware.NewHTTPResponseWriter(writer)
		next.ServeHTTP(response, request)

		if response.Written() {
			return
		}

		n.log.V(5).Info("debugging request", "uri", request.RequestURI, "method", request.Method)
		n.reverseProxy.ServeHTTP(response, request)
	})
}

func hasBearerToken(request *http.Request) bool {
	parts := strings.Fields(request.Header.Get("Authorization"))

	return len(parts) >= 2 && strings.EqualFold(parts[0], "Bearer")
}

func (n *kubeFilter) authorizationMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !slices.Contains(authorization.Paths, request.URL.Path) {
			next.ServeHTTP(writer, request)

			return
		}

		// Self-review requests are forwarded to the API server using the
		// caller's own bearer token whenever one is available,
		// instead of having the proxy impersonate the user together with every
		// one of their groups.
		//
		// Impersonating a token that carries hundreds of groups makes the API
		// server authorize each group impersonation individually, which is
		// extremely slow.
		// A self-review answered with the caller's own
		// credentials returns the exact same result at a fraction of the cost.

		w := httptest.NewRecorder()

		if hasBearerToken(request) {
			n.reverseProxy.ServeHTTP(w, request)
		} else {
			next.ServeHTTP(w, request)
		}

		result := w.Result()

		defer func() {
			_ = result.Body.Close()
		}()

		body, err := io.ReadAll(result.Body)
		if err != nil {
			n.log.Error(err, "cannot read response body")

			return
		}

		request, username, groups, err := req.ResolveUserAndGroups(request, n.authTypes, n.usernameClaimField, n.writer, n.ignoredImpersonationGroups, n.impersonationGroupsRegexp, n.skipImpersonationReview, n.xfcc_header, n.clientCAs)
		if err != nil {
			n.handleResolveUserAndGroupsError(writer, err)

			return
		}

		proxyTenants, capsuleIdentity, err := n.authorizationProxyTenants(request, username, groups)
		if err != nil {
			server.HandleError(writer, err, "cannot list Tenant resources")

			return
		}

		if capsuleIdentity || len(proxyTenants) > 0 {
			//nolint:contextcheck // Identity resolution preserves the caller's request context.
			body, err = n.mutateAuthorizationBody(request.Context(), body, result.Header.Get("Content-Type"), proxyTenants, capsuleIdentity)
			if err != nil {
				n.log.Error(err, "cannot mutate authorization object")
			}
		}

		for k, v := range result.Header {
			if k == "Content-Length" {
				continue
			}

			for _, sv := range v {
				writer.Header().Add(k, sv)
			}
		}

		writer.WriteHeader(result.StatusCode)

		//nolint:gosec // Preserve the Kubernetes API server response and its Content-Type, including errors.
		write, err := writer.Write(body)
		if err != nil {
			n.log.Error(err, "cannot write mutated authorization object to response", "bytesWritten", write)
		}
	})
}

// mutateAuthorizationBody retains upstream errors and the negotiated response
// encoding when a self-review cannot be augmented.
func (n *kubeFilter) mutateAuthorizationBody(ctx context.Context, body []byte, contentType string, proxyTenants []*tenant.ProxyTenant, capsuleIdentity bool) ([]byte, error) {
	obj, gvk, err := n.universalDecoder.Decode(body, nil, nil)
	if err != nil {
		return body, fmt.Errorf("cannot decode authorization object: %w", err)
	}

	if capsuleIdentity {
		if !n.mutateNamespaceGetReview(ctx, proxyTenants, obj) {
			err = authorization.MutateAuthorization(n.gates.Enabled(features.ProxyClusterScoped), proxyTenants, n.namespacedResources, n.clusterResources, &obj, *gvk)
		}
	} else {
		allowed, lookupErr := n.globalReviewGetAllowed(ctx, proxyTenants, obj)
		if lookupErr != nil || !allowed {
			return body, lookupErr
		}

		err = authorization.MutateGlobalAuthorization(proxyTenants, n.clusterResources, &obj, *gvk)
	}

	if err != nil {
		return body, err
	}

	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return body, err
	}

	switch mediaType {
	case "application/json":
		encoded, err := utils.JsonEncode(obj, n.scheme)
		if err != nil {
			return body, err
		}

		return encoded, nil
	case "application/vnd.kubernetes.protobuf":
		encoded, err := runtime.Encode(n.protoEncoder, obj)
		if err != nil {
			return body, err
		}

		return encoded, nil
	default:
		return body, nil
	}
}

func (n *kubeFilter) handleRequest(request *http.Request, selector labels.Selector, username string) {
	if n.auditor != nil {
		audit.SetMode(request.Context(), "selector")
	}

	// Requests handled with a selector are forwarded using the proxy ServiceAccount,
	// so the Kubernetes audit event cannot retain the original user through
	// impersonation. Record that identity before replacing the bearer token.
	n.log.V(5).Info("proxying filtered request", "username", username, "method", request.Method, "uri", request.URL.Path)

	req.SanitizeImpersonationHeaders(request)

	selectorValue := selector.String()

	q := request.URL.Query()
	if e := q.Get("labelSelector"); len(e) > 0 {
		n.log.V(4).Info("handling current labelSelector", "selector", e)

		v := strings.Join([]string{e, selectorValue}, ",")
		q.Set("labelSelector", v)
		n.log.V(4).Info("labelSelector updated", "selector", v)
	} else {
		q.Set("labelSelector", selectorValue)
		n.log.V(4).Info("labelSelector added", "selector", selectorValue)
	}

	n.log.V(4).Info("updating RawQuery", "query", q.Encode())
	request.URL.RawQuery = q.Encode()

	if token := n.BearerToken(); len(token) > 0 {
		n.log.V(10).Info("Updating the authorization header with the proxy bearer token")
		request.Header.Set("Authorization", "Bearer "+token)
	}
}

func (n *kubeFilter) impersonateHandler(writer http.ResponseWriter, request *http.Request) {
	ctx := request.Context()

	request, username, groups, err := req.ResolveUserAndGroups(request, n.authTypes, n.usernameClaimField, n.writer, n.ignoredImpersonationGroups, n.impersonationGroupsRegexp, n.skipImpersonationReview, n.xfcc_header, n.clientCAs)
	if err != nil {
		msg := "cannot retrieve user and group"

		if _, ok := errors.AsType[*req.ErrUnauthorized](err); ok {
			server.HandleUnauthorized(writer, err, msg)
		} else {
			server.HandleError(writer, err, msg)
		}

		return
	}

	n.log.V(4).Info("impersonating for the current request", "username", username, "groups", groups, "uri", request.URL.Path)

	if n.auditor != nil {
		audit.SetMode(ctx, "impersonation")
	}

	if token := n.BearerToken(); len(token) > 0 {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	// Dropping malicious header connection
	// https://github.com/projectcapsule/capsule-proxy/issues/188
	n.removingHopByHopHeaders(request)

	// Rebuild impersonation only from the resolved identity. Group filters also
	// apply when reviews are skipped; raw UID and extra headers are never resolved.
	req.SanitizeImpersonationHeaders(request)

	request.Header.Add(authenticationv1.ImpersonateUserHeader, username)

	for _, group := range groups {
		request.Header.Add(authenticationv1.ImpersonateGroupHeader, group)
	}
}

func (n *kubeFilter) ownerFromCapsuleToProxySetting(owners capsulerbac.OwnerListSpec) []v1beta1.OwnerSpec {
	out := make([]v1beta1.OwnerSpec, 0, len(owners))

	for _, owner := range owners {
		out = append(out, v1beta1.OwnerSpec{
			Kind:            owner.Kind,
			Name:            owner.Name,
			ProxyOperations: owner.ProxyOperations, //nolint:staticcheck // Preserve supported legacy tenant-owner permissions.
		})
	}

	return out
}

//nolint:funlen
func (n *kubeFilter) registerModules(root *mux.Router) {
	// We are using namespaces and tenants as default routes from the legacy
	// system, as their outcome heavily relies on the tenants config/status
	var modList []modules.Module
	if n.capsuleAvailable {
		modList = []modules.Module{
			namespace.List(n.roleBindingsReflector, n.reader),
			namespace.Get(n.roleBindingsReflector, n.reader),
			tenants.List(n.reader),
			tenants.Get(n.reader),
		}
	}

	// Discovery client
	discoveryClient := discovery.NewDiscoveryClientForConfigOrDie(ctrl.GetConfigOrDie())

	if n.gates.Enabled(features.ProxyClusterScoped) {
		apis, err := serverPreferredResources(discoveryClient)
		if err != nil {
			panic(err)
		}

		n.clusterResourceKinds = make(map[schema.GroupVersionResource]schema.GroupVersionKind, len(apis))

		for _, api := range apis {
			if !strings.Contains(api.URLName, "/") {
				resource := schema.GroupVersionResource{Group: api.Group, Version: api.Version, Resource: api.URLName}
				n.clusterResources = append(n.clusterResources, resource)
				n.clusterResourceKinds[resource] = schema.GroupVersionKind{Group: api.Group, Version: api.Version, Kind: api.Kind}
			}

			if !moduleGroupKindPresent(modList, api) {
				n.log.V(6).Info("adding generic cluster scoped resource", "url", api.Path())
				modList = append(modList, clusterscoped.List(n.reader, n.writer, api.Path()))
				modList = append(modList, clusterscoped.GetResource(schema.GroupVersionKind{Group: api.Group, Version: api.Version, Kind: api.Kind}, n.reader, n.writer, api.ResourcePath()))
			}
		}
	} else if n.capsuleAvailable {
		// Adds all legacy routes
		modList = append(modList, []modules.Module{
			node.List(n.reader),
			node.Get(n.reader),
			ingressclass.List(n.reader),
			ingressclass.Get(n.reader),
			storageclass.Get(n.reader),
			storageclass.List(n.reader),
			priorityclass.List(n.reader),
			priorityclass.Get(n.reader),
			runtimeclass.Get(n.reader),
			runtimeclass.List(n.reader),
			persistentvolume.Get(n.reader),
			persistentvolume.List(n.reader),
			metric.Get(n.reader),
			metric.List(n.reader),
		}...,
		)
	}

	// Get all API group resources
	apis, err := discoverAPI(ctrl.GetConfigOrDie())
	if err != nil {
		panic(err)
	}

	n.namespacedResources = sets.New[string]()

	for _, api := range apis {
		n.log.V(6).Info("adding generic namespaced resource", "url", api.Path())
		modList = append(modList, namespaced.CatchAll(
			n.writer,
			n.roleBindingsReflector,
			api.Path(),
			api.Group,
			api.Version,
			api.URLName,
		))
		n.namespacedResources.Insert(authorization.NamespacedResourceKey(api.Group, api.URLName))
	}

	for _, i := range modList {
		n.registerModule(root, i)
	}
}

func (n *kubeFilter) registerModule(root *mux.Router, mod modules.Module) {
	if namespaceGet, ok := mod.(namespace.GetModule); ok {
		n.namespaceGetModule = namespaceGet
	}

	rp := root.Path(mod.Path())
	if m := mod.Methods(); len(m) > 0 {
		rp = rp.Methods(m...)
	}

	sr := rp.Subrouter()
	sr.Use(
		middleware.CheckPaths(n.log, n.allowedPaths, n.impersonateHandler),
		middleware.CheckJWTMiddleware(n.writer),
		middleware.CheckUserInIgnoredIdentityMiddleware(n.writer, n.log, n.usernameClaimField, n.authTypes, n.ignoredUsernames, n.ignoredUserGroups, n.ignoredImpersonationGroups, n.impersonationGroupsRegexp, n.skipImpersonationReview, n.xfcc_header, n.clientCAs, n.impersonateHandler),
	)

	if !n.capsuleAvailable {
		sr.HandleFunc("", n.globalProxyHandler(mod))

		return
	}

	fallback := n.impersonateHandler
	if !n.requireCapsuleUser && n.gates.Enabled(features.ProxyClusterScoped) {
		globalMod := mod

		var resourceGVK schema.GroupVersionKind

		switch mod.GroupKind() {
		case schema.GroupKind{Group: corev1.GroupName, Kind: proxytypes.Namespaces}:
			resourceGVK = corev1.SchemeGroupVersion.WithKind("Namespace")
		case schema.GroupKind{Group: capsulev1beta2.GroupVersion.Group, Kind: proxytypes.Tenants}:
			resourceGVK = capsulev1beta2.GroupVersion.WithKind("Tenant")
		}

		if resourceGVK.Kind != "" {
			// Global-only access must not inherit tenant ownership or reflection.
			globalMod = clusterscoped.List(n.reader, n.writer, mod.Path())
			if strings.Contains(mod.Path(), "{name}") {
				globalMod = clusterscoped.GetResource(resourceGVK, n.reader, n.writer, mod.Path())
			}
		}

		fallback = n.globalProxyHandler(globalMod)
	}

	sr.Use(middleware.CheckUserInCapsuleGroupMiddleware(n.writer, n.managerReader, n.log, n.usernameClaimField, n.authTypes, n.ignoredImpersonationGroups, n.impersonationGroupsRegexp, n.skipImpersonationReview, n.xfcc_header, n.clientCAs, fallback))
	sr.HandleFunc("", n.moduleHandler(mod))
}

// moduleHandler shares identity and ownership snapshots prepared by middleware.
func (n *kubeFilter) moduleHandler(mod modules.Module) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		request, username, groups, err := req.ResolveUserAndGroups(request, n.authTypes, n.usernameClaimField, n.writer, n.ignoredImpersonationGroups, n.impersonationGroupsRegexp, n.skipImpersonationReview, n.xfcc_header, n.clientCAs)
		if err != nil {
			n.handleResolveUserAndGroupsError(writer, err)

			return
		}

		//nolint:contextcheck // ResolveUserAndGroups preserves cancellation and request-local identity.
		proxyTenants, err := n.getTenantsForOwner(request.Context(), username, groups)
		if err != nil {
			server.HandleError(writer, err, "cannot list Tenant resources")

			return
		}

		n.handleModule(writer, request, mod, proxyTenants, username)
	}
}

func (n *kubeFilter) handleModule(writer http.ResponseWriter, request *http.Request, mod modules.Module, proxyTenants []*tenant.ProxyTenant, username string) {
	selector, err := mod.Handle(
		proxyTenants,
		req.NewHTTP(
			request,
			n.authTypes,
			n.usernameClaimField,
			n.writer,
			n.ignoredImpersonationGroups,
			n.impersonationGroupsRegexp,
			n.skipImpersonationReview,
			n.xfcc_header,
			n.clientCAs,
		))

	switch {
	case err != nil:
		if t, ok := errors.AsType[moderrors.Error](err); ok {
			body, marshalErr := json.Marshal(t.Status())
			if marshalErr != nil {
				server.HandleError(writer, marshalErr, "cannot encode module error")

				return
			}

			writer.Header().Set("Content-Type", "application/json")

			if t.Status().Code > 0 {
				writer.WriteHeader(int(t.Status().Code))
			} else {
				writer.WriteHeader(http.StatusInternalServerError)
			}

			_, _ = writer.Write(body)

			return
		}

		server.HandleError(writer, err, err.Error())

		return
	case selector == nil:
		// if there's no selector, let it pass to the
		n.impersonateHandler(writer, request)
	default:
		n.handleRequest(request, selector, username)
	}
}

func (n *kubeFilter) recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}

			if err, ok := recovered.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(err)
			}

			n.log.Error(fmt.Errorf("%v", recovered), "panic while handling request")
			server.HandleError(writer, fmt.Errorf("internal server error"), "panic while handling request")
		}()

		next.ServeHTTP(writer, request)
	})
}

func (n *kubeFilter) handleResolveUserAndGroupsError(writer http.ResponseWriter, err error) {
	if _, ok := errors.AsType[*req.ErrUnauthorized](err); ok {
		server.HandleUnauthorized(writer, err, "cannot retrieve user and group from the request")

		return
	}

	server.HandleError(writer, err, "cannot retrieve user and group from the request")
}

func (n *kubeFilter) getTenantsForOwner(ctx context.Context, username string, groups []string) (proxyTenants []*tenant.ProxyTenant, err error) {
	if strings.HasPrefix(username, serviceaccount.ServiceAccountUsernamePrefix) {
		proxyTenants, err = n.getProxyTenantsForOwnerKind(ctx, capsulerbac.ServiceAccountOwner, username)
		if err != nil {
			return nil, fmt.Errorf("cannot get Tenants slice owned by Tenant Owner: %w", err)
		}
	} else {
		proxyTenants, err = n.getProxyTenantsForOwnerKind(ctx, capsulerbac.UserOwner, username)
		if err != nil {
			return nil, fmt.Errorf("cannot get Tenants slice owned by Tenant Owner: %w", err)
		}
	}

	// Find tenants belonging to a group
	for _, group := range groups {
		pt, err := n.getProxyTenantsForOwnerKind(ctx, capsulerbac.GroupOwner, group)
		if err != nil {
			return nil, fmt.Errorf("cannot get Tenants slice owned by Tenant Owner: %w", err)
		}

		proxyTenants = append(proxyTenants, pt...)
	}

	return
}

//nolint:funlen
func (n *kubeFilter) getProxyTenantsForOwnerKind(ctx context.Context, ownerKind capsulerbac.OwnerKind, ownerName string) (proxyTenants []*tenant.ProxyTenant, err error) {
	ownerIndexValue := fmt.Sprintf("%s:%s", ownerKind.String(), ownerName)

	tl, err := tenant.TenantsForOwner(ctx, n.managerReader, ownerKind, ownerName)
	if err != nil {
		return nil, fmt.Errorf("cannot retrieve Tenants list: %w", err)
	}

	n.log.V(8).Info("Tenant", "owner", ownerKind, "name", ownerName, "tenantList items", tl.Items, "number of tenants", len(tl.Items))

	proxySettings := &v1beta1.ProxySettingList{}
	if err = n.managerReader.List(ctx, proxySettings, client.MatchingFields{indexer.SubjectKindField: ownerIndexValue}); err != nil {
		n.log.Error(err, "cannot retrieve ProxySetting", "owner", ownerKind, "name", ownerName)
	}

	n.log.V(10).Info("Collected ProxySettings", "owner", ownerKind, "name", ownerName, "settings", proxySettings)

	for _, proxySetting := range proxySettings.Items {
		tntList := &capsulev1beta2.TenantList{}
		if err = n.managerReader.List(ctx, tntList, client.MatchingFields{".status.namespaces": proxySetting.GetNamespace()}); err != nil {
			n.log.Error(err, "cannot retrieve Tenant list for ProxySetting", "owner", ownerKind, "name", ownerName)

			continue
		}

		if len(tntList.Items) == 0 {
			continue
		}

		proxyTenants = append(proxyTenants, tenant.NewProxyTenant(tntList.Items[0], ownerName, ownerKind, proxySetting.Spec.Subjects, n.gates.Enabled(features.ProxyClusterScoped)))
	}

	// Consider Global ProxySettings
	if n.gates.Enabled(features.ProxyClusterScoped) {
		globalTenants, lookupErr := n.globalProxyTenantsForSubject(ctx, ownerKind, ownerName, ownerIndexValue)
		if lookupErr != nil {
			return nil, lookupErr
		}

		proxyTenants = append(proxyTenants, globalTenants...)
	}

	tenants := make([]string, 0, len(tl.Items))

	for _, t := range tl.Items {
		proxyTenants = append(proxyTenants, tenant.NewProxyTenant(t, ownerName, ownerKind, n.ownerFromCapsuleToProxySetting(t.Spec.Owners), n.gates.Enabled(features.ProxyClusterScoped)))
		tenants = append(tenants, t.GetName())
	}

	n.log.V(4).Info("Proxy tenant list", "owner", ownerKind, "name", ownerName, "tenants", tenants)

	return proxyTenants, nil
}

func (n *kubeFilter) removingHopByHopHeaders(request *http.Request) {
	connectionHeaderName, upgradeHeaderName, requestUpgradeType := "connection", "upgrade", ""

	if httpguts.HeaderValuesContainsToken(request.Header.Values(connectionHeaderName), upgradeHeaderName) {
		requestUpgradeType = request.Header.Get(upgradeHeaderName)
	}
	// Removing connection headers
	for _, f := range request.Header.Values(connectionHeaderName) {
		for sf := range strings.SplitSeq(f, ",") {
			if sf = textproto.TrimString(sf); sf != "" {
				request.Header.Del(sf)
			}
		}
	}

	if requestUpgradeType != "" {
		request.Header.Set(connectionHeaderName, upgradeHeaderName)
		request.Header.Set(upgradeHeaderName, requestUpgradeType)

		return
	}

	request.Header.Del(connectionHeaderName)
}

func bearerExpirationTime(tokenString string) time.Time {
	token, _, err := new(jwt.Parser).ParseUnverified(tokenString, jwt.MapClaims{})
	if err != nil || token == nil {
		return time.Time{}
	}

	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return time.Time{}
	}

	var mil int64

	switch iat := claims["exp"].(type) {
	case float64:
		mil = int64(iat)
	case json.Number:
		mil, _ = iat.Int64()
	}

	return time.Unix(mil, 0)
}
