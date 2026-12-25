---
title: Image Signatures
weight: 8
---
## Image signature policy

Sets the path of the [policy file](../../advanced-features/image-signatures/#policy-file), which lists the signers you trust for each image. Watchtower verifies a new image against it before an update.

```text
            Argument: --image-signature-policy
Environment Variable: WATCHTOWER_IMAGE_SIGNATURE_POLICY
                Type: String
             Default: None
```

- The path is inside the Watchtower container, so mount the file into it.
- Watchtower reads the file once at startup and exits when it can't load it.

## Require image signature

Refuses an update to an image that no rule of the image signature policy covers.

```text
            Argument: --require-image-signature
Environment Variable: WATCHTOWER_REQUIRE_IMAGE_SIGNATURE
                Type: Boolean
             Default: false
```

The `com.centurylinklabs.watchtower.require-image-signature` label sets this option for one container. See [Label precedence](../../getting-started/container-selection/#label-precedence).

{{< callout type="warning" >}}
Without [`image-signature-policy`](#image-signature-policy), no image has a rule, so this option refuses every update. Watchtower logs a warning at startup in that case.

{{< /callout >}}
