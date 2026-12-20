---
title: Image Signatures
weight: 4
---
Watchtower can verify the signature of a new image before it updates a container. A policy file lists which signers you trust for which images. An image from a trusted publisher updates as usual, while an image that someone else pushed under the same tag doesn't.

## Overview

Verification uses [Sigstore](https://www.sigstore.dev/) signatures, which [Cosign](https://docs.sigstore.dev/cosign/signing/signing_with_containers/) and GitHub's artifact attestations create. Watchtower reads the signatures from the registry and checks them itself. It doesn't need the `cosign` program.

For each container, Watchtower does the following:

1. Reads the digest of the image that the container's tag points to in the registry.
2. Finds the rules of the policy whose patterns match the image's repository.
3. Reads the signatures stored for that digest and verifies them against each matching rule.
4. Pulls the image and updates the container only when every matching rule passes. A failed rule in [warn mode](#warn-mode) is only logged.

The check normally happens before the pull, so Watchtower doesn't download any layer of an image that fails it. [Limitations](#limitations) describes the two cases in which the check follows the pull.

{{< callout type="warning" >}}
**Verification fails closed.**

An authority doesn't verify an image when Watchtower can't read the image's signatures or doesn't have the [trust root](#trust-roots) that the authority needs. A missing signature and an unreadable one are both treated as not verified.

{{< /callout >}}

## Configuration

Mount the policy file into the Watchtower container and set the [`image-signature-policy`](../../configuration/image-signatures/#image-signature-policy) configuration option to its path.

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
            - ./signature-policy.yaml:/signature-policy.yaml:ro
        environment:
            - WATCHTOWER_IMAGE_SIGNATURE_POLICY=/signature-policy.yaml
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
    --name watchtower \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -v ./signature-policy.yaml:/signature-policy.yaml:ro \
    --restart unless-stopped \
    nickfedor/watchtower \
    --image-signature-policy /signature-policy.yaml
```

{{< /tab >}}

{{< /tabs >}}

A policy that refers to key files or trust root files needs those files mounted as well.

Watchtower reads the policy once at startup. Restart Watchtower after you change the file. A policy with a mistake ends the startup with a message that gives the rule and the mistake.

## Policy File

The policy is a YAML file with a list of rules. Each rule lists image patterns and the authorities trusted for the images that match.

```yaml {filename="signature-policy.yaml"}
rules:
    - images:
          - ghcr.io/example/**
      authorities:
          - keyless:
                issuer: https://token.actions.githubusercontent.com
                identityRegexp: https://github\.com/example/app/\.github/workflows/release\.yml@refs/tags/v.*

    - images:
          - registry.example.com/vendor/*
      authorities:
          - key:
                path: keys/vendor.pub
```

Rules and authorities combine as follows:

- When several rules match an image, the image must pass all of them.
- A rule passes when one of its authorities verifies the image.
- Watchtower doesn't check an image outside the patterns of the rules.

### Image Patterns

A pattern matches the image's repository name without its tag. The name is the normalized one, which always starts with the registry host.

| Image | Normalized name |
| ----- | --------------- |
| `nginx:1.27` | `docker.io/library/nginx` |
| `nickfedor/watchtower` | `docker.io/nickfedor/watchtower` |
| `ghcr.io/example/app:latest` | `ghcr.io/example/app` |

- `*` matches within one path segment.
- `**` matches across path segments.

| Pattern | Matches |
| ------- | ------- |
| `ghcr.io/example/app` | That repository only |
| `ghcr.io/example/*` | `ghcr.io/example/app`, but not `ghcr.io/example/team/app` |
| `ghcr.io/example/**` | Every repository below `ghcr.io/example/` |
| `docker.io/library/*` | Every Docker Official Image |
| `**` | Every image |

Watchtower rejects a pattern that could never match, such as `nginx`, `ghcr.io/example/app:latest` or `docker.io/nginx`.

### Key Authority

A key authority accepts signatures made with one key pair. Give the public key as a file or inline.

```yaml
authorities:
    - key:
          path: keys/release.pub
    - key:
          data: |
              -----BEGIN PUBLIC KEY-----
              MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE...
              -----END PUBLIC KEY-----
```

A relative `path` is resolved against the directory of the policy file. If the signing key is in a KMS, export its public key with `cosign public-key` and use that file.

By default, a key's signature must also be in the Sigstore transparency log, as `cosign verify` requires. Set `transparencyLog: false` for a publisher that signs without the log.

```yaml
authorities:
    - key:
          path: keys/release.pub
      transparencyLog: false
```

### Keyless Authority

A keyless authority accepts signatures by an identity that Sigstore certified when the image was signed, which is how a GitHub Actions workflow signs without a long-lived key.

```yaml
authorities:
    - keyless:
          issuer: https://token.actions.githubusercontent.com
          identity: https://github.com/example/app/.github/workflows/release.yml@refs/tags/v1.2.3
```

| Field | Description |
| ----- | ----------- |
| `issuer` | The exact OIDC issuer of the identity |
| `issuerRegexp` | A regular expression for the issuer |
| `identity` | The exact identity, which is the certificate's subject alternative name |
| `identityRegexp` | A regular expression for the identity |
| `claims` | Other values of the certificate that must match exactly |

Set exactly one of `issuer` and `issuerRegexp`, and exactly one of `identity` and `identityRegexp`.

{{< callout type="warning" >}}
**A regular expression must match the whole value.**

Watchtower anchors every expression. This differs from `cosign verify`, where `--certificate-identity-regexp` matches any part of the identity. An expression copied from a Cosign command may need `.*` at its end.

{{< /callout >}}

The `claims` are the values Sigstore records about the build. They are stricter than the identity alone.

```yaml
authorities:
    - keyless:
          issuer: https://token.actions.githubusercontent.com
          identityRegexp: https://github\.com/example/app/\.github/workflows/.*
          claims:
              sourceRepositoryURI: https://github.com/example/app
              runnerEnvironment: github-hosted
```

Common claims are `sourceRepositoryURI`, `sourceRepositoryRef`, `sourceRepositoryOwnerURI`, `buildSignerURI`, `runnerEnvironment`, `githubWorkflowRepository` and `githubWorkflowRef`.

### Attestations

An authority can require attestations in place of a signature. Many projects publish build provenance without a plain signature.

```yaml
authorities:
    - keyless:
          issuer: https://token.actions.githubusercontent.com
          identityRegexp: https://github\.com/example/app/\.github/workflows/.*
      attestations:
          - predicateType: https://slsa.dev/provenance/v1
```

- An authority with `attestations` needs every listed attestation from its signer. It doesn't need a signature.
- To require a signature and an attestation, write two rules for the same images.
- Watchtower checks who made the attestation and that it's about the image. It doesn't evaluate the attestation's content.

### Warn Mode

A rule with `mode: warn` logs a warning when it fails and lets the update go ahead. Use it to try a rule before you enforce it.

```yaml
rules:
    - images:
          - ghcr.io/example/**
      mode: warn
      authorities:
          - key:
                path: keys/release.pub
```

### Signatures in Another Repository

Some publishers store signatures apart from the image. Set `source` to the repository that has them.

```yaml
authorities:
    - key:
          path: keys/vendor.pub
      source: registry.example.com/signatures/app
```

Watchtower reads that repository with the credentials it has for its registry.

### Trust Roots

A keyless signature, and a key's signature in the transparency log, is verified against a Sigstore trust root. A key's signature with `transparencyLog: false` is verified without one. By default, that's the public Sigstore instance. Watchtower downloads its trust root from `tuf-repo-cdn.sigstore.dev` when it first needs it and again once a day. When a later download fails, Watchtower goes on verifying against the trust root it has and tries the download again. Only a Watchtower that never downloaded one has no trust root.

For a private Sigstore deployment, or without access to that host, add a trusted root file under `trustRoots` and refer to it from an authority.

```yaml
trustRoots:
    internal: roots/trusted_root.json

rules:
    - images:
          - registry.example.com/**
      authorities:
          - keyless:
                issuer: https://oidc.example.com
                identityRegexp: .*@example\.com
            trustRoot: internal
```

The file is a Sigstore trusted root in JSON. A file with one trusted root per line also works, which is what `gh attestation trusted-root` writes. Each trusted root in such a file is its own Sigstore instance. A signature is valid when one of them accepts it.

## Requiring a Rule

By default, an image outside every rule's patterns updates as usual. The [`require-image-signature`](../../configuration/image-signatures/#require-image-signature) configuration option changes that, and refuses an update to any image without a rule.

To require a rule for one container, set its label.

```yaml {filename="docker-compose.yml"}
services:
    app:
        image: ghcr.io/example/app:latest
        labels:
            - com.centurylinklabs.watchtower.require-image-signature=true
```

The policy file says who is trusted for an image. The option and the label only say whether an image may update without a rule.

## Verifying Watchtower

Watchtower's own images are signed by its release workflow. With this rule in the policy file, Watchtower verifies its own image before it updates itself. The rule covers the release tags on both registries.

```yaml {filename="signature-policy.yaml"}
rules:
    - images:
          - docker.io/nickfedor/watchtower
          - ghcr.io/nicholas-fedor/watchtower
      authorities:
          - keyless:
                issuer: https://token.actions.githubusercontent.com
                identityRegexp: https://github\.com/nicholas-fedor/watchtower/\.github/workflows/build\.yaml@refs/tags/v.*
```

```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
            - ./signature-policy.yaml:/signature-policy.yaml:ro
        environment:
            - WATCHTOWER_IMAGE_SIGNATURE_POLICY=/signature-policy.yaml
```

The `nightly` tag is signed from the main branch. Its identity ends with `@refs/heads/main`.

## Behavior

### Skipped Updates

When the policy doesn't accept an image, Watchtower skips the container and reports it as skipped with the reason. It logs a warning the first time it sees that image for that container. Later checks of the same image log at debug level, so a notification isn't repeated on every poll.

Publishers push an image first and its signature a moment later. An update that arrives in between is skipped once and applied at the next check.

### Repeated Checks

Watchtower remembers an image that passed for 24 hours and doesn't read its signatures again in that time. Containers that run the same image are verified together. An image that failed is checked again at every poll, so a signature that arrives later is found.

### No-Pull Mode

With [`no-pull`](../../configuration/update-behavior/#disable-image-pulling), Watchtower updates to the image that's already in the local store. It still verifies that image by its registry digest, which means it reads the signatures from the registry. For an image with several registry digests, one that passes is enough. An image without a registry digest, such as a local build, fails a rule that covers it.

### Monitor-Only Mode

Verification also runs in monitor-only mode, where Watchtower reports an image that the policy doesn't accept as skipped and not as an available update.

## Limitations

- **Old-style attestations aren't read.** Attestations must be stored as Sigstore bundles, which Cosign 3 and GitHub's attestations with `push-to-registry` create. Signatures in the older Cosign format are verified.
- **Rollbacks aren't detected.** A signature proves who published an image. It doesn't prove that the image is the newest one, so an older signed image under the tag is accepted.
- **Without the registry's digest, the check follows the pull.** If Watchtower can't read the tag's digest from the registry, it pulls the image first and verifies the pulled image. An image that fails then stays in the local store, and the container isn't updated.
- **A tag can move during an update.** Watchtower verifies the registry's digest and then pulls the tag. If the tag moved in between, it verifies the pulled image as well and skips the update when that fails. The pulled image then stays in the local store. Watchtower checks the local tag once more after its last pull and its last Git build, before it recreates the containers that it updates from a registry. The services of a Compose project that it rebuilds from Git aren't part of that check, since Compose recreates them during the build and the rules don't apply to an image built from Git. An image that another program pulls under the tag after the check isn't verified.
- **Images built from Git aren't verified.** An image that Watchtower builds for [Git monitoring](../git-monitoring/) has no registry signature, and the rules don't apply to it. A Git-watched container that requires a rule, by the option or its label, isn't rebuilt.
- **Compose jobs pull on their own.** When a Compose job has to create a dependency whose image is missing, Compose pulls that image without this check.
- **The HTTP API's check doesn't verify.** [`/v1/check`](../../http-api/endpoints/check/) reports an update as available without verifying it. The update itself is verified.
