---
title: Image Cooldown
weight: 7
---
## Cooldown delay

Sets how old a new image must be before Watchtower updates a container to it.

```text
            Argument: --cooldown-delay
Environment Variable: WATCHTOWER_COOLDOWN_DELAY
                Type: String
             Default: None
```

- Units are `s`, `m`, `h`, `d` (days), `w` (weeks), and `M` (months of 30 days). You can combine them, as in `1w12h`.
- The `com.centurylinklabs.watchtower.cooldown-delay` label overrides this option for one container.

{{< callout type="warning" >}}
This option delays *all* updates, including critical security patches.

{{< /callout >}}

The [image cooldown guide](../../advanced-features/image-cooldown/) describes the check and its limitations.

## Cooldown platform

The cooldown check reads the age of a multi-platform image for the platform that Watchtower runs on.
Set these environment variables when the monitored containers use another platform, such as `arm64` containers monitored from an `amd64` host.
They have no command-line arguments and don't affect anything besides the cooldown check.

| Environment variable                   | Sets                                                                             | Default                      |
|----------------------------------------|----------------------------------------------------------------------------------|------------------------------|
| `WATCHTOWER_COOLDOWN_PLATFORM_OS`      | The operating system, such as `linux`                                            | Watchtower's own             |
| `WATCHTOWER_COOLDOWN_PLATFORM_ARCH`    | The architecture, such as `arm64`                                                | Watchtower's own             |
| `WATCHTOWER_COOLDOWN_PLATFORM_VARIANT` | The variant, such as `v7`. Required for an image with more than one ARM variant  | None                         |
