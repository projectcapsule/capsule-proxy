# Capsule Proxy

This project is an add-on for [Capsule](https://github.com/projectcapsule/capsule), the operator providing multi-tenancy in Kubernetes.

`capsule-proxy` allows to overcome the limitations of Kubernetes API Server on listing owned cluster-scoped resources, like Namespace, Ingress and Storage Classes, Nodes, and others covered by Capsule.

## ProxySetting access boundary

Namespace-scoped `ProxySetting` objects support delegation within their associated
tenant. Their deprecated `spec.subjects[].clusterResources` field is ignored by
the proxy and must be omitted or empty. Administrators must move any intended
cluster-resource grants to `GlobalProxySettings`, with `ProxyClusterScoped` enabled.
Access to create or modify `GlobalProxySettings` must remain administrator-controlled.

When upgrading, roll out the fixed proxy to every replica and update the
`ProxySetting` CRD. The runtime restriction also protects against grants stored
before the CRD update; updating the CRD alone does not neutralize existing grants
on older proxy replicas. Remove obsolete namespaced grants after migration.

## Global grants for non-Capsule users

By default, proxy grants require a recognized Capsule identity. To allow any
authenticated subject to use matching `GlobalProxySettings`, set
`--require-capsule-user=false` and `--feature-gates=ProxyClusterScoped=true`.
With Helm, set `options.requireCapsuleUser: false` and add the feature gate to
`options.extraArgs`.

Ignored identities keep their native forwarding behavior. For non-Capsule
callers, a global rule must match the subject, API group, resource, and operation;
other requests use caller impersonation and Kubernetes RBAC. A matching rule
whose selector selects no objects returns an empty list. Global grants do not
enable watches, mutations, or access to resources inside selected namespaces.
Global-only requests use the generic cluster-resource handlers and do not inherit
tenant ownership or reflected namespace access.

All conditions within a selector must match; separate matching rules grant the
union of their selections. GET accepts any complete matching rule. LIST can
combine identical rules or rules that differ only in one positive label value
set, preserving their other conditions. Other rule combinations return a
Kubernetes BadRequest rather than broadening access across label combinations.

Capsule is optional in this mode. If the selected CapsuleConfiguration is absent
at startup, the proxy skips Capsule configuration reconciliation, tenant indexes,
tenant delegation, and RBAC reflection. Namespace access then uses the generic
cluster-resource handlers. Install the proxy's CRDs and RBAC as usual. When the
CapsuleConfiguration exists, the existing tenant-aware behavior remains enabled.
Availability is checked at startup; restart the proxy when Capsule or the
selected configuration is installed or removed. Unexpected discovery/read errors still
fail startup.

## Routing cluster resources to another cluster

With `ProxyClusterScoped` enabled, an administrator can set `spec.cluster` on a
`GlobalProxySettings` to route matching cluster-scoped requests to another
Kubernetes API server:

```yaml
apiVersion: capsule.clastix.io/v1beta1
kind: GlobalProxySettings
metadata:
  name: solar-proxy-settings
spec:
  cluster:
    kubeconfig:
      secretName: operator-cluster
      secretNamespace: capsule-system
      secretKey: kubeconfig
  rules:
    - subjects:
        - kind: User
          name: alice
      clusterResources:
        - apiGroups: [custom-api.customer]
          resources: [databases]
          operations: [Create, Update, Delete]
```

The Secret is in the proxy's local cluster. Its selected key (default:
`kubeconfig`) must contain a kubeconfig with a current context, an HTTPS server,
and inline token or client certificate credentials. Embed CA and certificate/key
data; file references, executable credential plugins, auth-provider plugins, and
embedded impersonation settings are unsupported. The proxy must be able to reach
the configured server. Updating the CRDs and every proxy replica is required.

Authentication and Capsule identity recognition remain local. The referenced
credentials connect to the destination and impersonate the resolved caller and
groups. Requests for caller-specified impersonation are reviewed on that
destination. The destination must permit those credentials to create
SubjectAccessReviews and impersonate the appropriate users and groups; it must
also grant the resulting caller native RBAC for **every** operation, including
List and Get. A routing rule alone grants no destination RBAC. The usual
`--require-capsule-user` gate still applies, and ignored identities and explicitly
allowed resource paths retain their local behavior.

Rules match subjects, API groups, resource names, and operations. Use plural
resource names from destination discovery, including an explicit subresource
where needed. Supported operations are List, Get, Watch, Create, Update, Patch,
Delete, and DeleteCollection. Omitted operations retain the List/Get default;
legacy List also grants Get. Watch, Patch, and DeleteCollection require their own
operations. These additional operations require `spec.cluster`. This version
supports cluster-scoped resources only; namespaced requests remain local.
Remote label selectors are unsupported and report `Ready=False`; destination
RBAC supplies the resource access boundary. Caller query selectors, watch
parameters, bodies, native responses, and streaming remain upstream-controlled.

Unmatched requests stay local. Matching rules that select different Secret
references, or overlap a local selector grant, return Conflict (409). Settings
using the same Secret namespace/name/key share a destination. An unavailable or
unreconciled matching setting returns ServiceUnavailable (503), with no local
fallback. Upstream transport failures return BadGateway (502). Remote rules do
not add local permissions. Discovery includes matching remote resources, and
matching SelfSubjectAccessReviews run on the destination; broad
SelfSubjectRulesReviews and OpenAPI schemas remain local. Clients validating a
remote-only CRD against local OpenAPI may need to disable client-side schema
validation; the destination still performs its native validation.

Connections, transports, and discovery are cached and shared by Secret reference.
Secret changes invalidate cached credentials; setting updates and deletion
invalidate their routes. Readiness probes run during reconciliation, at most
once per connection every 30 seconds. `status.observedGeneration` and the `Ready`
condition report the processed configuration and connectivity/discovery state,
including missing Secrets, invalid kubeconfigs, and unsupported rules. Readiness
does not assert that every caller has destination RBAC. Existing watches retain
their native lifetime; configuration changes affect subsequent requests.

Destination API clients use `--client-connection-qps` and
`--client-connection-burst`. Caller-requested impersonation requires one
destination review per requested group and user, so many groups can consume that
review budget and increase latency. Ordinary authenticated identities without
impersonation headers do not need those additional reviews.

The metrics endpoint exports one-hot readiness gauges, removed when the setting
is deleted:

```promql
capsule_proxy_globalproxysettings_condition{name="solar-proxy-settings",condition="Ready",status="True"}
capsule_proxy_globalproxysettings_condition{name="solar-proxy-settings",condition="Ready",status="False"}
capsule_proxy_globalproxysettings_condition{name="solar-proxy-settings",condition="Ready",status="Unknown"}
```

## Documentation

You can find more detailed documentation [here](https://capsule.clastix.io/docs/general/proxy).

## Maintainers

Please, refer to the maintainers file available [here](.github/maintainers.yaml).

## Development

Use `devbox shell` and `task --list` for the locked development toolchain. See
[DEVELOPMENT.md](DEVELOPMENT.md) for setup, prek hooks, tests and chart commands.

## Contributions

This is an open-source software released with Apache2 [license](./LICENSE). Feel free to open issues and pull requests. You're welcome!

Contributing is available in the related [guide](./CONTRIBUTING.md).
