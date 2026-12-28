# Regression tests

The `e2e` package is guarded by `//go:build e2e`. It exercises a running proxy,
a real Kubernetes API server, Capsule admission webhooks, and both controllers.
No fake clients or locally constructed proxy handlers are used in these suites.

Ordinary `go test ./...` and `task test` run unit tests without Kubernetes.
`task test:cli` runs the CLI regression tests independently. `task test` also
enables the race detector and writes `coverage.out` without regenerating code.

## Running e2e

Enter `devbox shell` first, or prefix tasks with `devbox run --`. Docker must be
running. The full suite runs in GitHub Actions; select only new and impacted
suites locally. The `e2e` task builds the image before provisioning Kubernetes,
uses a temporary administrator kubeconfig, and deletes its cluster on success or
failure. It saves failure diagnostics under `dist/e2e` before cleanup; GitHub
Actions uploads those logs. It refuses to reuse an existing
cluster. `e2e:build`, `e2e:install`, and `e2e:exec` can be run separately when
you want to retain the environment for inspection.

The Ginkgo CLI is tracked as a Go tool in `go.mod`, so dependency maintenance
includes its checksums. `task e2e:check-runner` checks the CLI and compiles the
e2e suite with read-only module dependencies, without a cluster; `task e2e` runs
that check before building the image and provisioning Kubernetes.
An empty spec selection fails the run.

Use a disposable cluster for the full suite. Some existing cases use fixed
tenant names and broad test-label cleanup.

```sh
task e2e                         # full suite in CI; use E2E_ARGS locally
task e2e:build                   # create a cluster for manual inspection
task e2e:install                 # install dependencies and the current proxy
task e2e:exec -- --label-filter=namespaced # select tests against the prepared cluster
task e2e:exec E2E_ARGS='--label-filter=namespaced'
task e2e:exec E2E_ARGS='--label-filter=reflection'
task e2e:exec E2E_ARGS='--label-filter=proxysetting-security'
task e2e:exec E2E_ARGS='--label-filter=probes'
task e2e:exec E2E_ARGS="--label-filter='xfcc || credentials'"
task e2e:exec E2E_ARGS='--label-filter=global-access'
task e2e:exec E2E_ARGS='--label-filter=audit'
task e2e:exec E2E_ARGS='--label-filter=namespace-global-rules'
task e2e:exec E2E_ARGS='--label-filter=legacy-nodes'
```

`E2E_ARGS` can also be set on `task e2e` to provision and run a scoped suite.
`KIND_CLUSTER` defaults to `capsule`; `KIND_NODE_IMAGE` defaults to the supported
Kubernetes image in Taskfile. Use `task e2e:destroy` to clean up a manually
provisioned cluster. `CAPSULE_PROXY_MODE=http` selects HTTP for both installation
and generated kubeconfigs; HTTPS is the default. Certificate setup uses mkcert
without installing its CA into system trust. The generated kubeconfigs trust
that CA explicitly.

User credential setup waits for each approved CSR to contain an issued
certificate before reading it. Client certificates and keys are embedded in
mode-0600 kubeconfigs. The `credentials` label checks these fixtures and exercises
certificate-authenticated access and cross-tenant denials with two real tenants.

The `xfcc` suite starts an isolated copy of the installed proxy with only XFCC
authentication enabled and a custom header. It creates two tenants, verifies
CA-issued owner certificates and cross-tenant denials, then rejects missing/empty
hashes, mismatched hashes, and self-signed administrator certificates with and
without matching hashes. Requests send no TLS client certificate or bearer token.
It also records direct and proxied namespace GET latency for the same certificate
identity; the proxy sample includes the Pod port-forward transport.

XFCC requires both a nonempty SHA-256 `Hash` matching the DER `Cert` and a
certificate valid for client authentication under the configured Kubernetes CA
pool (the same pool used for incoming TLS client certificates). This applies to
HTTP and HTTPS listeners. System roots and the forwarded certificate itself do
not supply trust. A hash does not authenticate its sender: a trusted upstream
proxy must verify client possession and replace caller-supplied XFCC headers;
restrict direct access with `--trusted-proxy-cidrs`.

The new `namespaced` and `reflection` suites generate unique tenant, namespace,
role, and subject names and delete only their own fixtures. Tests wait for tenant
status, owner RBAC, and reflection cache updates. Positive visibility checks run
before negative assertions so an unready proxy cannot pass by returning nothing.
Ordered suites share fixtures and continue independent cases after a failure.

The administrator kubeconfig selected by `KUBECONFIG` must permit impersonation.
The new suites authenticate to the proxy with those credentials and impersonate
distinct User, Group, and ServiceAccount identities. The ServiceAccount fixture
is real; its requests use impersonation, not TokenRequest credentials. The proxy
checks impersonation with the real API server. Group identities include
`projectcapsule.dev`, which the standard test CapsuleConfiguration recognizes.

By default, the proxy URL and server CA come from `hack/alice.kubeconfig` generated
by `task e2e:kubeconfigs`. To test a locally running proxy instead:

```sh
KUBECONFIG=/path/to/test-cluster.kubeconfig \
E2E_PROXY_URL=https://127.0.0.1:19443 \
E2E_PROXY_CA_FILE=/path/to/proxy-ca.crt \
go test -tags e2e ./e2e -run TestE2e -timeout 30m -args \
  -ginkgo.label-filter='namespaced || reflection' -ginkgo.fail-fast
```

The proxy must run with reflection and caching enabled. The standard e2e install
also enables `ProxyClusterScoped`. Capsule's webhooks must be reachable; an API
server with offline admission webhooks is not a usable e2e environment.

The `legacy-nodes` suite starts an isolated copy of the installed proxy with
`ProxyClusterScoped=false`. It requires two real nodes with metrics and creates
two tenants to check legacy node and node-metric operation grants, subject matching,
cross-tenant selection, native mutation denials, and revocation. Denied collection
requests use the legacy `not allowed` BadRequest response; denied named reads are
NotFound. The main proxy workload is unchanged.
It also records direct and proxied named-read latency and throughput for the same
subject and selected node, granting native GET access only to that node. Proxy
timings include authentication, tenant lookup, node selection, and the pod
port-forward transport.

The `global-access` suite requires the main proxy's default
`--require-capsule-user=true`. It creates two real tenants and isolated Pods using
the installed proxy image, testing `false` both with Capsule integration and
with an absent CapsuleConfiguration. It does not modify the main workload.
The administrator needs Pod creation, logs, and port-forward permissions. Cases
cover non-Capsule subjects, ignored identities, selector updates, empty selections,
revocation, native RBAC, and self-reviews. The workload records direct and proxied
namespace LIST latency for the same impersonated identity and selected objects;
the proxy comparison includes authentication, impersonation reviews, and the
API-server port-forward transport overhead.
Startup unit tests additionally cover missing Capsule APIs and fatal read errors.
The `selector-isolation` case checks complete selector matches, rejected LIST
unions, and named self-reviews with two real tenants present. Self-review cases
cover omitted, exact, and wildcard API versions.

The `impersonation` suite uses real ServiceAccount tokens and two tenants to check
native namespace access, group filtering, and the identity observed by Kubernetes.
It covers default reviews, both group filter options, and skipped reviews, with
isolated proxy copies for the non-default modes. Forwarding rebuilds user/group
headers from the resolved identity in every mode and drops inbound UID/extra
headers. Filtered requests also drop those attributes. Own-tenant reads and exact
cluster-wide visibility are checked alongside cross-tenant denials. The workload
records comparable direct/proxy GET timings; proxy copies include port-forwarding.
Run it locally with `task e2e:exec E2E_ARGS='--label-filter=impersonation'`.
The `namespace-global-rules` suite exercises the Capsule namespace module with
two real tenants and namespaces without Tenant owner references. It checks
GlobalProxySettings grants for Users, Groups, and ServiceAccounts, exact LIST
and GET visibility, GET-only rules, legacy LIST rules, cross-tenant exclusions,
unsupported mutations, and selector/subject updates and deletion. Named namespace
self-reviews use the same GET module, including ownership and reflected access;
the suite checks matching decisions and RoleBinding revocation. It also records
direct/proxied named-review latency with identical native namespace GET rights
and zero/eight extra groups. The excluded-namespace comparison intentionally
differs: native RBAC allows it, while the proxy's tenant/selector boundary denies it.
It uses the main proxy with `ProxyClusterScoped=true` and the default Capsule
identity gate. Ordinary LIST/rules reviews do not need this named namespace lookup.
Named reviews preserve native answers for exact `allowedPaths`/`publicPaths`
targets, and return the same denial for missing and inaccessible namespaces. The
missing-namespace GET forwarding fallback remains unchanged and is not a review
grant. Bypass cases use a real ServiceAccount token, native named GET permissions,
and an additional Tenant to exercise both the route and the self-review path.
An isolated copy of the changed proxy also exercises `--disable-caching=true`;
its named-review workload includes the extra authoritative namespace API read
and pod port-forward transport overhead.

The `probes` suite creates two tenants, checks tenant visibility and cross-tenant
denials, and makes 200 readiness and liveness requests per running proxy pod.
It reads `go_goroutines` from the pod's metrics endpoint before and after each
batch to catch retained connections. The administrator needs `pods/proxy` access;
the pod endpoints use the chart's ports 8081 (probes) and 8080 (metrics).
`E2E_PROXY_POD_SELECTOR` defaults to `app.kubernetes.io/name=capsule-proxy`;
set it to the changed deployment's labels when testing a separate proxy release.
The API endpoint in `E2E_PROXY_URL` must point at that same changed proxy.
Run with HTTPS enabled to exercise the original readiness transport leak.

The `proxysetting-security` suite also requires the updated ProxySetting CRD. It
creates two real tenants, gives one owner namespaced ProxySetting write access,
checks create/update/patch rejection of cluster-resource grants, and verifies
tenant-scoped delegation and administrator-controlled global grants, including
non-owner access and revocation. The suite runs serially and requires a disposable
cluster: one case temporarily removes the namespaced field's `maxItems` constraint
to store a pre-upgrade grant, restores it (also registered as cleanup), then proves
the running proxy ignores that stored grant. Run the full
label with `ProxyClusterScoped=true`; with the gate disabled, select
`--label-filter='proxysetting-security && !proxysetting-global'`. Unit regressions
additionally cover User, Group, and ServiceAccount grants, both gate settings,
subject boundaries, forwarding constraints, and namespace-read call counts.

## Coverage

| Suite | Resources and cases |
| --- | --- |
| Namespaced access | Pods, ConfigMaps, Secrets, Services, ServiceAccounts, PVCs, Deployments, StatefulSets, CronJobs, NetworkPolicies, and Roles |
| Subjects | Owners of one/multiple tenants, co-owners, group members, service accounts, non-owners, a user named like an owner group, the same service account name in a different namespace, and an owner with no namespaces |
| Listing behavior | Exact namespace/name sets, restricted owner RBAC, direct namespace lists and 403s, label/field selectors, conflicting tenant selectors, no selector, pagination, and ownership removal |
| Reflection | Pods, ConfigMaps, Secrets, Deployments, and NetworkPolicies; Role and ClusterRole references for User, Group, ServiceAccount, and mixed subjects |
| Reflection exclusions | Missing/false/case-mismatched labels, get-only/watch-only rules, wrong resource/API group, and resourceNames restrictions |
| Reflection changes | Wildcards, duplicate bindings, ownership plus reflection, subject replacement, label/rule grants and removal, binding deletion, deleted Role/ClusterRole references, and grants after cached denials |

Reflection currently expands resource-list access to the tenant associated with
the binding's namespace, including sibling namespaces. Namespace-scoped requests
still use Kubernetes RBAC. The suite explicitly records both behaviors.

## Request audit

The `audit` suite starts isolated copies of the installed proxy with audit on and off. It uses two real tenants and checks the caller and impersonated user, selector rewriting, a cross-tenant denial, verb filters, secret metadata in JSON and Protobuf, and repeated watch events. It reads the proxy's Pod logs and compares the events with the response `Audit-ID`. The suite works without a Kubernetes audit backend.

## CLI coverage and existing discrepancies

`cli_test.go` uses the same flag registration and option construction as `main`.
An explicit inventory covers all 35 registered flags and their defaults and
fails when the inventory changes. Tests cover invalid input, repeated and empty
lists, flag-state isolation, runtime wiring, and the following behavior:

| Arguments | Assertions |
| --- | --- |
| `allowed-paths`, `public-paths` | Replacement/append semantics, exact path matching, overlap rejection, middleware routing |
| `audit-enabled`, `audit-verbs`, `audit-returned-object`, `audit-watch-returned-objects` | Opt-in defaults and repeated flags, including comma-separated verbs in one rule |
| `trusted-proxy-cidrs`, `xfcc-header-name` | IPv4/IPv6 source restrictions, malformed CIDRs, custom certificate headers and wrong-header rejection |
| `auth-preferred-types`, `oidc-username-claim` | Authentication ordering, provider restriction, TLS/token/XFCC identities, TokenReview identity behavior |
| `ignored-user-group`, `ignored-username` | Matching/nonmatching identities and either-option bypass |
| `require-capsule-user` | Default, on/off, repeated parsing, listener wiring, optional Capsule discovery, and fail-closed read errors |
| `ignored-impersonation-group`, `impersonation-group-regexp` | Filtered impersonation groups and invalid regular expressions |
| `feature-gates` | Each gate on/off, isolated parses, AllAlpha, invalid gates, and real request review decisions for SkipImpersonationReview |
| `listening-port`, `enable-ssl`, `ssl-cert-path`, `ssl-key-path` | Server options, certificate/key paths, missing files, and TLS flags incompatible with HTTP |
| `disable-caching`, `enable-reflector`, `rolebindings-resync-period` | All cache/reflector combinations, actual reader selection, default/custom resync periods |
| `client-connection-qps`, `client-connection-burst` | Kubernetes REST configuration, fractional QPS, invalid numbers/overflow |
| `metrics-addr`, `enable-pprof`, `capsule-configuration-name` | Manager endpoints and selected CapsuleConfiguration controller |
| `enable-leader-election`, `webhook-port` | Parsed values and current inactive manager wiring |
| `zap-devel`, `zap-encoder`, `zap-log-level`, `zap-stacktrace-level`, `zap-time-encoding` | Actual emitted logs, verbosity, encoders, stack traces, timestamps and invalid values |

These tests establish the current refactoring baseline. They do **not** fix these
existing discrepancies between help text and runtime behavior:

- `enable-leader-election` is parsed, but manager leader election is hard-coded off.
- `webhook-port` has no effect because no webhook hooks are enabled.
- `ProxyAllNamespaced` is registered but not consulted; namespaced discovery runs regardless.
- `oidc-username-claim` is carried through options, but TokenReview supplies the username.
- `XForwardedClientCert` is advertised but rejected. The stale generated enum
  currently exposes that provider as `AuthType(3)`.
- The ISO8601 encoder override wins over `zap-time-encoding`; the dependency
  accepts `nanos` although its help advertises `nano`.
- TLS certificate/key help mentions default paths, but both flag defaults are empty.

Fixing one of these behaviors should deliberately update its regression tests.
