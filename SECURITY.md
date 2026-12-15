# Security Policy

The Capsule community has adopted this security disclosures and response policy to ensure we responsibly handle critical issues.

## Bulletins

For information regarding the security of this project please join our [slack channel](https://kubernetes.slack.com/archives/C03GETTJQRL).


## Covered Repositories and Issues

When we say "a security vulnerability in capsule" we mean a security issue
in any repository under the [projectcapsule GitHub organization](https://github.com/projectcapsule/).

This reporting process is intended only for security issues in the capsule
project itself, and doesn't apply to applications _using_ capsule or to
issues which do not affect security.

Don't use this process if:

  * You have issues with your capsule installation or configuration
  * Your issue is not security related


### Explicitly Not Covered: Vulnerability Scanner Reports

We do not accept reports which amount to copy and pasted output from a vulnerability
scanning tool **unless** work has specifically been done to confirm that a vulnerability
reported by the tool _actually exists_ in capsule.

## Reporting a Vulnerability

To report a security issue or vulnerability, [submit a private vulnerability report via GitHub](https://github.com/projectcapsule/capsule-proxy/security/advisories/new) to the repository maintainers with a description of the issue, the steps you took to create the issue, affected versions, and, if known, mitigations for the issue.

Describe the issue in English, ideally with some example configuration or code which allows the issue to be reproduced. Explain why you believe this to be a security issue in capsule-proxy, if that's not obvious. should contain the following:

     * description of the problem
     * precise and detailed steps (include screenshots)
     * the affected version(s). This may also include environment relevant versions.
     * any possible mitigations

If the issue is confirmed as a vulnerability, we will open a Security Advisory and acknowledge your contributions as part of it.

## Reponse

Response times could be affected by weekends, holidays, breaks or time zone differences. That said, the security response team will endeavour to reply as soon as possible, ideally within 5 working days.

## Security Contacts

[Maintainers](./github/maintainers.yaml) of this project are responsible for the security of the project as outlined in this policy.

# Release artifacts

New releases publish the image at `ghcr.io/projectcapsule/capsule-proxy` and
the OCI Helm chart at `ghcr.io/projectcapsule/charts/capsule-proxy`. See the
[published packages](https://github.com/orgs/projectcapsule/packages?repo_name=capsule-proxy).

## Verify build provenance

Current image and Helm release workflows call reviewed, SHA-pinned reusable
builders in `projectcapsule/github-actions`. An unprivileged job builds the image
or packages the chart; a fresh job validates, publishes, signs, and attests it.
The publisher executes only central code and has exclusive access to signing
credentials. The official GitHub attestation action generates the standard SLSA v1 predicate.
See the [builder trust model](https://github.com/projectcapsule/github-actions/blob/main/release-builder/README.md).

This design implements the isolation and provenance controls for SLSA Build Level
3. Validate the GitHub-hosted release and consumer policy before claiming Level 3
for its artifacts. The scope is images and OCI charts produced by these builders;
the separate GoReleaser binary workflow has its own signing process.

Install the [GitHub CLI](https://cli.github.com/manual/gh_attestation_verify) and
authenticate to GitHub and GHCR as required. Set the following from independently
trusted release information:

- `IMAGE_DIGEST` and `CHART_DIGEST`: published `sha256:...` digests.
- `SOURCE_COMMIT`: the full source commit referenced by the release tag.
- `BUILDER_COMMIT`: the full reviewed central workflow commit pinned in the
  release's `docker-publish.yml` and `helm-publish.yml`.

For the proxy image:

```sh
gh attestation verify "oci://ghcr.io/projectcapsule/capsule-proxy@$IMAGE_DIGEST" \
  --repo projectcapsule/capsule-proxy \
  --signer-workflow projectcapsule/github-actions/.github/workflows/release-ko.yml \
  --signer-digest "$BUILDER_COMMIT" \
  --source-digest "$SOURCE_COMMIT" \
  --deny-self-hosted-runners
```

For its Helm chart:

```sh
gh attestation verify "oci://ghcr.io/projectcapsule/charts/capsule-proxy@$CHART_DIGEST" \
  --repo projectcapsule/capsule-proxy \
  --signer-workflow projectcapsule/github-actions/.github/workflows/release-helm.yml \
  --signer-digest "$BUILDER_COMMIT" \
  --source-digest "$SOURCE_COMMIT" \
  --deny-self-hosted-runners
```

These checks require the
approved builder identity, revision, and source commit. Use verification JSON to
also enforce the expected build type and external parameters when applying a
stricter deployment policy. Verification of a signature alone does not enforce
these builder requirements.

## Verify image and chart signatures

The builders also sign immutable registry references using keyless Cosign. For
an image:

```sh
cosign verify "ghcr.io/projectcapsule/capsule-proxy@$IMAGE_DIGEST" \
  --certificate-identity "https://github.com/projectcapsule/github-actions/.github/workflows/release-ko.yml@$BUILDER_COMMIT" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  -a repo=projectcapsule/capsule-proxy -a "ref=$SOURCE_COMMIT"
```

For a chart, use its chart reference/digest and `release-helm.yml` in the
certificate identity. See [Cosign verification](https://docs.sigstore.dev/cosign/verifying/verify/).

## Verify release archives

GoReleaser publishes a `.sigstore.json` bundle alongside each signed archive and
checksum file. Download the artifact and its matching bundle, and set `VERSION`
to the release version without the leading `v`. For a Linux arm64 archive:

```sh
ARCHIVE="capsule-proxy_${VERSION}_linux_arm64.tar.gz"
cosign verify-blob --bundle "$ARCHIVE.sigstore.json" \
  --certificate-identity "https://github.com/projectcapsule/capsule-proxy/.github/workflows/releaser.yml@refs/tags/v$VERSION" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "$ARCHIVE"
```

The bundle includes the signature, signing certificate, and verification
material. Use Cosign 3 or newer for this format.

## Native image SBOMs

ko generates native SPDX JSON documents for the multi-platform image index and
each platform image. CI retains the files as `sbom-capsule-proxy` workflow artifacts
and attaches them at `sha256-<image-digest>.sbom` tags in the image repository.
For example, with `crane` and `jq` installed:

```sh
IMAGE_NAME=ghcr.io/projectcapsule/capsule-proxy
SBOM_TAG="$IMAGE_NAME:sha256-${IMAGE_DIGEST#sha256:}.sbom"
SBOM_LAYER=$(crane manifest "$SBOM_TAG" | jq -er '.layers[0].digest')
crane blob "$IMAGE_NAME@$SBOM_LAYER" | jq
```

The index SBOM identifies the per-platform images. Their SBOMs use the same tag
format with the corresponding platform image digest.

## Earlier releases

Existing SLSA generator provenance remains valid. Releases predating the new
builders retain their original signing identity, provenance format, and SBOM
format, and may use the former `peak-scale` namespace. Consult `SECURITY.md` at
that release tag for its verification commands; new GitHub attestations use
`gh attestation verify`.

# Credits

Our Security Policy and Workflows are based on the work of the [Kyverno](https://github.com/kyverno) and [Cert-Manager](https://github.com/cert-manager) community.
