---
title: Running Multiple Instances
weight: 14
---
When Watchtower starts, it stops and removes the other Watchtower instances on its Docker host. To run more than one instance on a host, give each one its own scope. An instance then leaves the containers and the Watchtower instances outside its scope alone.

Watchtower doesn't remove an instance whose network it joins, because that would cut off its own network. If two instances share a network this way, give them different scopes so that they don't update the same containers.

A container outside an instance's scope is still recreated when it joins the network of a container that the instance recreates or has a legacy link to it (see [Linked Containers](../linked-containers/)).

## Scoped instances

Set the [`scope`](../../configuration/container-selection/#scope-filter) configuration option of the instance, and set the `com.centurylinklabs.watchtower.scope` label to the same name on the containers it manages, including its own.

In this example, `watchtower` manages `app` and itself:

```yaml
services:
    app:
        image: myapps/app
        labels:
            - "com.centurylinklabs.watchtower.scope=myscope"

    watchtower:
        image: nickfedor/watchtower
        volumes:
            - "/var/run/docker.sock:/var/run/docker.sock"
        environment:
            - WATCHTOWER_SCOPE=myscope
        labels:
            - "com.centurylinklabs.watchtower.scope=myscope"
```

{{< callout type="warning" >}}
Without the scope label on its own container, a scoped instance counts as unscoped to other instances. An unscoped instance on the same host then removes it at startup.

{{< /callout >}}

## Unscoped instances

An instance without a scope, or with the scope `none`, manages the containers that have no scope. A container has no scope when its label is missing, empty, or set to `none`.

An unscoped instance can run next to scoped ones. This one leaves the containers of the previous example alone:

```yaml
services:
    watchtower:
        image: nickfedor/watchtower
        volumes:
            - "/var/run/docker.sock:/var/run/docker.sock"
        environment:
            - WATCHTOWER_SCOPE=none
```

## Scope from the container label

Without the [`scope`](../../configuration/container-selection/#scope-filter) configuration option, Watchtower takes its scope from the `com.centurylinklabs.watchtower.scope` label of its own container.

If Watchtower can't read the label at startup, it exits with an error, rather than run without a scope. [Startup errors](../../configuration/introduction/#startup-errors) describes how to start it again. Set the option to avoid the dependency on the label.
