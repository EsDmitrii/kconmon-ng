# Verify a release

Every release is built and signed by `.github/workflows/release.yaml` running on
the release tag, with keyless [Sigstore](https://www.sigstore.dev/) signing
through GitHub's OIDC token. Nothing is signed with a long-lived key, so what
you check is the identity of the workflow run that did the signing: this
repository's release workflow, on the tag of the version you install.

| Artifact | Signature | Build provenance (from 3.0.0) |
| --- | --- | --- |
| Images `ghcr.io/esdmitrii/kconmon-ng-{agent,controller,console}` | cosign, by digest | SLSA provenance on the image index, in GHCR and in the repository's attestations |
| Helm chart `oci://ghcr.io/esdmitrii/charts/kconmon-ng` | cosign, by digest | none |
| Archives, deb/rpm packages, SBOMs on the GitHub release | `checksums.txt` signed as a blob | SLSA provenance on every file `checksums.txt` lists |

The examples use 3.0.0; put your version in the tag, the image tags and the
file names. You need [cosign](https://docs.sigstore.dev/cosign/system_config/installation/)
v3 and, for the provenance, the [GitHub CLI](https://cli.github.com/) with its
`attestation` command.

```bash
VERSION=3.0.0
IDENTITY="https://github.com/EsDmitrii/kconmon-ng/.github/workflows/release.yaml@refs/tags/v${VERSION}"
ISSUER=https://token.actions.githubusercontent.com
```

## Images

```bash
for c in agent controller console; do
  cosign verify "ghcr.io/esdmitrii/kconmon-ng-${c}:${VERSION}" \
    --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER" >/dev/null
done
```

cosign resolves the tag to the image index and checks the signature on that
digest. Pin the digest it verified (`ghcr.io/...@sha256:...`) in what you
deploy: a tag can be moved later, a digest cannot. `:latest` points at the same
index as the newest stable version and carries the same signature.

The provenance names the workflow, the commit and the tag that built the index:

```bash
for c in agent controller console; do
  gh attestation verify "oci://ghcr.io/esdmitrii/kconmon-ng-${c}:${VERSION}" \
    --repo EsDmitrii/kconmon-ng \
    --signer-workflow EsDmitrii/kconmon-ng/.github/workflows/release.yaml \
    --source-ref "refs/tags/v${VERSION}"
done
```

`gh` reads the attestation from GitHub's attestations API; add
`--bundle-from-oci` to read the copy stored in GHCR next to the image instead.

## Helm chart

```bash
cosign verify "ghcr.io/esdmitrii/charts/kconmon-ng:${VERSION}" \
  --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER" >/dev/null
```

## Archives, packages and SBOMs

Download the files you need together with `checksums.txt` and
`checksums.txt.sigstore.json` from the GitHub release, then check the
signature over the checksums and each file against them:

```bash
gh release download "v${VERSION}" --repo EsDmitrii/kconmon-ng \
  --pattern checksums.txt --pattern checksums.txt.sigstore.json \
  --pattern "kconmon-ng_${VERSION}_linux_amd64.tar.gz"

cosign verify-blob --bundle checksums.txt.sigstore.json \
  --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER" checksums.txt
sha256sum --ignore-missing -c checksums.txt   # shasum -a 256 --ignore-missing -c on macOS
```

The provenance of a downloaded file:

```bash
gh attestation verify "kconmon-ng_${VERSION}_linux_amd64.tar.gz" \
  --repo EsDmitrii/kconmon-ng \
  --signer-workflow EsDmitrii/kconmon-ng/.github/workflows/release.yaml \
  --source-ref "refs/tags/v${VERSION}"
```

Releases before 3.0.0 carry the signatures but no provenance, so
`gh attestation verify` finds nothing for them.
