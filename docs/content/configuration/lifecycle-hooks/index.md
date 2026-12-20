---
title: Lifecycle Hooks
weight: 10
---
## Enable Lifecycle Hooks

Enables lifecycle hook execution.
Lifecycle hooks are disabled by default.

```text
            Argument: --enable-lifecycle-hooks
Environment Variable: WATCHTOWER_LIFECYCLE_HOOKS
                Type: Boolean
             Default: false
```

## Lifecycle UID

Sets the default user ID to run lifecycle hooks as when no container-specific UID is specified.

```text
            Argument: --lifecycle-uid
Environment Variable: WATCHTOWER_LIFECYCLE_UID
                Type: Integer
             Default: None
```

{{< callout type="info" >}}
The value must be from 0 to 2147483647, the highest ID the container runtime accepts.
Watchtower exits at startup if it is outside that range.
A value of 0 keeps the UID of the container's configured user.
When the configured user leaves out the group, Docker picks the group of the UID the hook runs as.

Container-specific labels (`com.centurylinklabs.watchtower.lifecycle.uid`) take precedence over this global setting.

See [Lifecycle Hooks](../../advanced-features/lifecycle-hooks/).

{{< /callout >}}

## Lifecycle GID

Sets the default group ID to run lifecycle hooks as when no container-specific GID is specified.

```text
            Argument: --lifecycle-gid
Environment Variable: WATCHTOWER_LIFECYCLE_GID
                Type: Integer
             Default: None
```

{{< callout type="info" >}}
The value must be from 0 to 2147483647, the highest ID the container runtime accepts.
Watchtower exits at startup if it is outside that range.
A value of 0 keeps the group the container's configured user names.
Without one, Docker picks the group of the user the hook runs as.

Container-specific labels (`com.centurylinklabs.watchtower.lifecycle.gid`) take precedence over this global setting.

See [Lifecycle Hooks](../../advanced-features/lifecycle-hooks/).

{{< /callout >}}
