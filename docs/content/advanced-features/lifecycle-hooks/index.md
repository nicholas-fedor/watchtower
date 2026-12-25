---
title: Lifecycle Hooks
weight: 9
---
Lifecycle hooks run commands inside monitored containers at set points of an update. A hook can back up a database before its container stops.

## Hook types

An update session runs the hooks in this order:

| Hook            | Runs for                                       | When                                       |
|-----------------|------------------------------------------------|--------------------------------------------|
| **Pre-check**   | Every monitored container                      | Before Watchtower checks for updates       |
| **Pre-update**  | A running container that Watchtower updates    | Right before the old container stops       |
| **Post-update** | A container that Watchtower updated            | Right after the new container starts       |
| **Post-check**  | Every monitored container                      | After all updates                          |

- A session that checks some of the containers runs the check hooks in those containers alone. Such sessions come from [container schedules](../container-schedules/#scheduled-runs), [updates on container start](../update-on-container-start/), and update requests with an [`image` or `container` parameter](../../http-api/endpoints/update/#parameters).
- A hook can't run in a container that isn't running. Watchtower still updates the container.
- Check hooks don't run when a session ends before the first container check. This happens when Watchtower can't order the containers by their dependencies, as when two of them share a name.
- A monitored container that Watchtower recreates because of a container it depends on runs its hooks as usual.
- Watchtower skips the pre-update and post-update hooks of a monitor-only or unmonitored container that it recreates because the container joins the network of a recreated container or has a legacy link to one.

## Configuration

### Enabling lifecycle hooks

Hooks are off by default.
Turn them on with the [`enable-lifecycle-hooks`](../../configuration/lifecycle-hooks/#enable-lifecycle-hooks) configuration option on the Watchtower container.

### Defining hook commands

Set the commands and their timeouts as labels on the monitored container:

| Label                                                          | Sets                |
|----------------------------------------------------------------|---------------------|
| `com.centurylinklabs.watchtower.lifecycle.pre-check`           | Pre-check command   |
| `com.centurylinklabs.watchtower.lifecycle.pre-check-timeout`   | Pre-check timeout   |
| `com.centurylinklabs.watchtower.lifecycle.pre-update`          | Pre-update command  |
| `com.centurylinklabs.watchtower.lifecycle.pre-update-timeout`  | Pre-update timeout  |
| `com.centurylinklabs.watchtower.lifecycle.post-update`         | Post-update command |
| `com.centurylinklabs.watchtower.lifecycle.post-update-timeout` | Post-update timeout |
| `com.centurylinklabs.watchtower.lifecycle.post-check`          | Post-check command  |
| `com.centurylinklabs.watchtower.lifecycle.post-check-timeout`  | Post-check timeout  |

{{< callout type="warning" >}}
The container needs every tool that its commands use, such as `sh` or `jq`.

{{< /callout >}}

### Advanced configuration

#### Custom timeouts

A hook times out after 1 minute.
To change that, set the hook's timeout label to a whole number of minutes.
A value of `0` turns the timeout off.

```dockerfile {filename="Give the pre-update hook 5 minutes"}
LABEL com.centurylinklabs.watchtower.lifecycle.pre-update-timeout="5"
```

Watchtower warns about any other value, such as `-1` or `1.5`, and uses the default.

#### Custom user execution

A hook runs as the container's configured user and group.
To use another user, set the UID and GID for all containers or for one. A label overrides the option:

| Option for all containers                                             | Label for one container                         |
|-----------------------------------------------------------------------|------------------------------------------------|
| [`lifecycle-uid`](../../configuration/lifecycle-hooks/#lifecycle-uid) | `com.centurylinklabs.watchtower.lifecycle.uid` |
| [`lifecycle-gid`](../../configuration/lifecycle-hooks/#lifecycle-gid) | `com.centurylinklabs.watchtower.lifecycle.gid` |

- A UID alone keeps the configured group, and a GID alone keeps the configured user. Without a configured group, Docker uses the group of the user the hook runs as.
- A value of `0` counts as unset, and a label of `0` turns the option off for its container. To run a hook as root, the container's configured user has to be root.
- A label outside 0 to 2147483647 logs a warning, and Watchtower ignores it.
- Labels from the image count too, so an image can choose the user its hooks run as.

## Execution details

### Hook output and security

Hook output can come from a compromised app or a third-party image, so Watchtower treats it as untrusted text:

- It keeps the last 2 KiB. A leading `…` marks output that lost its beginning.
- It cleans the text as it does all [text from outside Watchtower](../../notifications/templates/#text-from-outside-watchtower), so hook output can't pass for one of Watchtower's own notification lines.
- It replaces the user information of URLs, such as the `dana:s3cret` in `https://dana:s3cret@git.example.com`, with `xxxxx`.
- It never acts on the output. How the update goes on depends on the exit code.

Output goes to the debug log. When a pre-update hook fails, its output also goes to the error log and to notifications. Reports show it in the error of the failed container, and so do the [update](../../http-api/endpoints/update/) and [history](../../http-api/endpoints/history/) endpoints of the HTTP API.
The event stream of the HTTP API doesn't include hook output.

{{< callout type="warning" >}}
**Keep secrets out of hook output**

When a pre-update hook fails, Watchtower can send its output to every notification service and every client of the HTTP API, including any credentials that commands such as `set -x`, `env`, and `curl -v` print. Apart from the user information of URLs, Watchtower doesn't recognize secrets. Query values such as `?token=…` stay as printed, and a fragment such as `token@host` can remain when the 2 KiB limit cuts a URL. Write verbose output to a file inside the container or to `/dev/null`, and print no more than a short reason when the command fails.

{{< /callout >}}

### Environment variables

Hook commands receive the `WT_CONTAINER` environment variable, a JSON object with these fields:

```json {filename="WT_CONTAINER"}
{
    "name": "my-app",
    "id": "abc123def456...",
    "image_name": "nginx:latest",
    "stop_signal": "SIGTERM",
    "labels": {
        "com.centurylinklabs.watchtower.backup-type": "full"
    }
}
```

- The name has no leading `/`.
- The ID has its full length.
- Watchtower leaves out labels that don't start with `com.centurylinklabs.watchtower.`.

```bash {filename="Read a field and a label with jq"}
NAME=$(echo "$WT_CONTAINER" | jq -r '.name')
BACKUP_TYPE=$(echo "$WT_CONTAINER" | jq -r '.labels["com.centurylinklabs.watchtower.backup-type"] // "default"')
```

### Exit code handling

The exit code of the pre-update hook has these effects:

| Exit code          | Effect                                       |
|--------------------|----------------------------------------------|
| 0                  | The update goes on                           |
| 75 (`EX_TEMPFAIL`) | Watchtower skips the container this session  |
| Any other          | The container's update fails                 |

Watchtower logs a failure of any other hook and goes on.

When a hook skips a container that joins another container's network or links to it, Watchtower may not update that other container either. Recreating it would leave the skipped container bound to the removed copy (see [Linked Containers](../linked-containers/)).

## Practical examples

### Database backup and migration

```yaml
services:
  postgres:
    image: postgres:13
    environment:
      POSTGRES_DB: mydb
      POSTGRES_USER: user
      POSTGRES_PASSWORD: 'DB_PASSWORD'
    volumes:
      - postgres_data:/var/lib/postgresql/data
      - ./backup.sh:/usr/local/bin/backup.sh:ro
      - ./migrate.sh:/usr/local/bin/migrate.sh:ro
    labels:
      - "com.centurylinklabs.watchtower.lifecycle.pre-update=/usr/local/bin/backup.sh"
      - "com.centurylinklabs.watchtower.lifecycle.pre-update-timeout=10"
      - "com.centurylinklabs.watchtower.lifecycle.post-update=/usr/local/bin/migrate.sh"
      - "com.centurylinklabs.watchtower.lifecycle.post-update-timeout=15"

  watchtower:
    image: nickfedor/watchtower:latest
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
    environment:
      - WATCHTOWER_LIFECYCLE_HOOKS=true

volumes:
  postgres_data:
```

Replace *`DB_PASSWORD`* with a password for the database user, and keep the quotes around it so that YAML reads every character as part of it. Inside the quotes, write each `'` as `''`. Write each `$` as `$$`, because Compose reads a `$` as the start of a variable even inside quotes.

### Conditional updates

```dockerfile {filename="Skip updates while a maintenance file exists"}
LABEL com.centurylinklabs.watchtower.lifecycle.pre-update="/bin/bash -c 'if [ -f /tmp/maintenance ]; then exit 75; else exit 0; fi'"
```

### Synology DSM graceful shutdown

Synology devices send a warning when anything other than their own Docker service stops a container.
The [synology-stop example](https://github.com/nicholas-fedor/watchtower/tree/main/examples/lifecycle-hooks/synology-stop) stops containers through Synology's DSM Web API instead.
Its [README](https://github.com/nicholas-fedor/watchtower/blob/main/examples/lifecycle-hooks/synology-stop/README.md) covers the setup.

{{< callout type="warning" >}}
The example needs further testing and validation.

{{< /callout >}}

## Troubleshooting

With the [`debug`](../../configuration/logging-and-output/#debug) configuration option on, Watchtower logs each hook it runs with lines such as `Executing pre-update command` and `Executed command`.

- **A hook doesn't run**: Check that hooks are on, that the label has the right name, and that the container is running.
- **A hook times out**: Raise its timeout or set it to `0`.
- **Permission denied**: Set a UID and GID that can run the command.
