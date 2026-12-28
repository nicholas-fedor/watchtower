---
title: Image Signatures
weight: 4
---
Watchtower can verify the signature of a new image before it updates a container. A policy file lists which signers you trust for which images. An image from a trusted publisher updates as usual, while an image that someone else pushed under the same tag doesn't.

Verification uses [Sigstore](https://www.sigstore.dev/) signatures, which [Cosign](https://docs.sigstore.dev/cosign/signing/signing_with_containers/) and GitHub's artifact attestations create. Watchtower reads them from the registry itself, without another program.

Before Watchtower pulls a new image, it verifies the image's digest against every policy rule that matches the image. It doesn't update the container unless each of these rules passes. A failed rule in [warn mode](#warn-mode) logs a warning instead. [Limitations](#limitations) describes the cases in which the check follows the pull.

{{< callout type="warning" >}}
**Verification fails closed**

A signature counts as missing when Watchtower can't read it or doesn't have its [trust root](#trust-roots).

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

Mount the key files and trust root files that the policy refers to as well. Watchtower reads the policy once at startup, so restart Watchtower after you change it. A policy with a mistake ends the startup.

## Policy file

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

- When more than one rule matches an image, the image must pass each of them.
- A rule passes when one of its authorities verifies the image.
- Watchtower doesn't check an image outside the patterns of the rules.

### Image patterns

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
| `ghcr.io/example/app` | That repository and no other |
| `ghcr.io/example/*` | `ghcr.io/example/app`, but not `ghcr.io/example/team/app` |
| `ghcr.io/example/**` | Every repository below `ghcr.io/example/` |
| `docker.io/library/*` | Every Docker Official Image |
| `**` | Every image |

Watchtower rejects a pattern that could never match, such as `nginx`, `ghcr.io/example/app:latest`, or `docker.io/nginx`.

### Key authority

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

A relative `path` starts at the directory of the policy file. If the signing key is in a KMS, export its public key with `cosign public-key` and use that file.

By default, a key's signature must also be in the Sigstore transparency log, as `cosign verify` requires. Set `transparencyLog: false` for a publisher that signs without the log.

```yaml
authorities:
    - key:
          path: keys/release.pub
      transparencyLog: false
```

### Keyless authority

A keyless authority accepts signatures by an identity that Sigstore certified at the time of signing, which is how a GitHub Actions workflow signs without a long-lived key.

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
| `claims` | Other values that the certificate must have. Patterns don't work here |

Set either `issuer` or `issuerRegexp`, and either `identity` or `identityRegexp`.

{{< callout type="warning" >}}
A regular expression must match the whole value. In `cosign verify`, `--certificate-identity-regexp` matches any part of the identity, so an expression copied from a Cosign command may need `.*` at its end.

{{< /callout >}}

The `claims` are values that Sigstore records about the build:

```yaml
authorities:
    - keyless:
          issuer: https://token.actions.githubusercontent.com
          identityRegexp: https://github\.com/example/app/\.github/workflows/.*
          claims:
              sourceRepositoryURI: https://github.com/example/app
              runnerEnvironment: github-hosted
```

Common claims are `sourceRepositoryURI`, `sourceRepositoryRef`, `sourceRepositoryOwnerURI`, `buildSignerURI`, `runnerEnvironment`, `githubWorkflowRepository`, and `githubWorkflowRef`.

### Attestations

An authority can require attestations in place of a signature. Some projects publish build provenance without a plain signature.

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
- Watchtower checks who made the attestation and that it's about the image. It doesn't check the attestation's content.

### Warn mode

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

### Signatures in another repository

Some publishers store signatures apart from the image. Set `source` to the repository that has them.

```yaml
authorities:
    - key:
          path: keys/vendor.pub
      source: registry.example.com/signatures/app
```

Watchtower reads that repository with the credentials it has for its registry.

### Trust roots

Watchtower verifies keyless signatures and transparency log entries against a Sigstore trust root. By default, it uses the public Sigstore instance. It downloads that trust root from `tuf-repo-cdn.sigstore.dev` at first use and then once a day. When a later download fails, it keeps using the trust root it has.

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

The file is a Sigstore trusted root in JSON. A file with one trusted root per line also works, which is what `gh attestation trusted-root` writes. A signature is valid when one of them accepts it.

## Requiring a rule

By default, an image outside every rule's patterns updates as usual. The [`require-image-signature`](../../configuration/image-signatures/#require-image-signature) configuration option changes that, and refuses an update to any image without a rule.

To require a rule for one container, set its label.

```yaml {filename="docker-compose.yml"}
services:
    app:
        image: ghcr.io/example/app:latest
        labels:
            - com.centurylinklabs.watchtower.require-image-signature=true
```

## Verifying Watchtower

Watchtower's release workflow signs its images. With this rule in the policy file, Watchtower verifies its own image before it updates itself. The rule covers the release tags on both registries.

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

The workflow signs the `nightly` tag from the main branch. The identity of that tag ends with `@refs/heads/main`.

## Behavior

- **Skipped updates**: Watchtower reports a container whose new image fails as skipped, with the reason. It logs a warning the first time it sees that image for the container and logs later checks at debug level. The next check finds a signature that the publisher pushes after the image.
- **Repeated checks**: Watchtower doesn't verify an image again for 24 hours after it passed.
- **No-pull mode**: With [`no-pull`](../../configuration/update-behavior/#disable-image-pulling), Watchtower verifies the image in the local store by its registry digest and still reads the signatures from the registry. An image without a registry digest, such as a local build, fails a rule that covers it.
- **Monitor-only mode**: Watchtower reports an image that fails as skipped and not as an available update.

## Limitations

- **Old-style attestations aren't read.** Watchtower reads attestations in Sigstore bundles, which Cosign 3 and GitHub's attestations with `push-to-registry` create. It still verifies signatures in the older Cosign format.
- **Rollbacks aren't detected.** A signature proves who published an image. It doesn't prove that the image is the newest one, so Watchtower accepts an older signed image under the tag.
- **Without the registry's digest, the check follows the pull.** If Watchtower can't read the tag's digest from the registry, it pulls the image first and verifies the pulled image. An image that fails then stays in the local store, and the container isn't updated.
- **A tag can move during an update.** If the tag moves between the check and the pull, Watchtower verifies the pulled image as well and skips the update when that fails. The pulled image then stays in the local store. If another program moves the tag after the last check, Watchtower creates the container from the verified image's ID instead of the tag. `docker ps` then shows that ID as the container's image until the next update.
- **Images built from Git aren't verified.** An image that Watchtower builds for [Git monitoring](../git-monitoring/) has no registry signature, and the rules don't apply to it. A Git-watched container that requires a rule, by the option or its label, isn't rebuilt.
- **Compose jobs pull on their own.** When a Compose job has to create a dependency whose image is missing, Compose pulls that image without this check.
- **The HTTP API's check doesn't verify.** [`/v1/check`](../../http-api/endpoints/check/) reports an update as available without verifying it. Watchtower verifies the image when it updates the container.
