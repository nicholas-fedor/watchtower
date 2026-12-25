---
title: Lifecycle Hooks
weight: 10
---
## Enable lifecycle hooks

Runs the [lifecycle hooks](../../advanced-features/lifecycle-hooks/) that container labels define.

```text
            Argument: --enable-lifecycle-hooks
Environment Variable: WATCHTOWER_LIFECYCLE_HOOKS
                Type: Boolean
             Default: false
```

## Lifecycle UID

Sets the user ID that lifecycle hooks run as.

```text
            Argument: --lifecycle-uid
Environment Variable: WATCHTOWER_LIFECYCLE_UID
                Type: Integer
             Default: None
```

## Lifecycle GID

Sets the group ID that lifecycle hooks run as.

```text
            Argument: --lifecycle-gid
Environment Variable: WATCHTOWER_LIFECYCLE_GID
                Type: Integer
             Default: None
```

{{< callout type="info" >}}
Both options take a value from 0 to 2147483647. Watchtower exits at startup when a value is outside that range.
A value of 0 has the same effect as leaving the option unset.

The `com.centurylinklabs.watchtower.lifecycle.uid` and `com.centurylinklabs.watchtower.lifecycle.gid` labels override the options for one container.
See [Custom user execution](../../advanced-features/lifecycle-hooks/#custom-user-execution).

{{< /callout >}}
