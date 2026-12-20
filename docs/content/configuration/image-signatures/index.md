---
title: Image Signatures
weight: 8
---
## Image Signature Policy

Sets the path of the file that contains the image signature policy.

Before Watchtower updates a container, it verifies the new image against the rules of the policy that cover it. When a rule fails, Watchtower skips the update, and the container goes on running its current image. A rule in [warn mode](../../advanced-features/image-signatures/#warn-mode) logs a warning instead and lets the update go ahead.

```text
            Argument: --image-signature-policy
Environment Variable: WATCHTOWER_IMAGE_SIGNATURE_POLICY
                Type: String
             Default: (empty / disabled)
```

- The path is read inside the Watchtower container, so mount the file into it.
- Watchtower reads the file once at startup. A file that it can't load ends the startup.
- An image outside every rule's patterns updates as usual, unless [`require-image-signature`](#require-image-signature) applies.

{{< callout type="info" >}}
See [Image Signatures](../../advanced-features/image-signatures/) for the policy file format, examples and limitations.

{{< /callout >}}

## Require Image Signature

Refuses an update to an image that no rule of the image signature policy covers.

```text
            Argument: --require-image-signature
Environment Variable: WATCHTOWER_REQUIRE_IMAGE_SIGNATURE
                Type: Boolean
             Default: false
```

- A rule that covers the image always applies, whatever this option is set to.
- Set the `com.centurylinklabs.watchtower.require-image-signature` label on a container to require a rule for that container alone.
- The label combines with the option as described in [Label Precedence](../../getting-started/container-selection/#label-precedence).

{{< callout type="warning" >}}
Without [`image-signature-policy`](#image-signature-policy), no image has a rule, so this option refuses every update. Watchtower logs a warning at startup in that case.

{{< /callout >}}
