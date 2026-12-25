---
title: Git Monitoring
weight: 6
---
The [Git monitoring guide](../../advanced-features/git-monitoring/) explains how to set it up.

## Git enable

Turns on Git monitoring for every container that has a repository. The [`com.centurylinklabs.watchtower.git-watch`](../../advanced-features/git-monitoring/#labels) label overrides it for one container.

```text
            Argument: --git-enable
Environment Variable: WATCHTOWER_GIT_ENABLE
                Type: Boolean
             Default: false
```

## Git image

Sets the Git repository for containers with an image name, as [`image=repo[#ref][@policy]`](../../advanced-features/git-monitoring/#per-image-mapping).
Repeat the argument for more entries, or separate the entries of the environment variable with newlines.

```text
            Argument: --git-image
Environment Variable: WATCHTOWER_GIT_IMAGE
                Type: String array
             Default: None
```

## Git auth token

Sets the token for private repositories over [HTTPS](../../advanced-features/git-monitoring/#https). It takes precedence over the user name and password.

```text
            Argument: --git-auth-token
Environment Variable: WATCHTOWER_GIT_AUTH_TOKEN
                Type: String
             Default: None
```

The value can also be the path of a file, such as a [Docker Secret](../../getting-started/docker-secrets/).

## Git username

Sets the user name for private repositories over HTTPS.

```text
            Argument: --git-username
Environment Variable: WATCHTOWER_GIT_USERNAME
                Type: String
             Default: None
```

Unlike the token and the password, the user name can't be the path of a file.

## Git password

Sets the password for private repositories over HTTPS.

```text
            Argument: --git-password
Environment Variable: WATCHTOWER_GIT_PASSWORD
                Type: String
             Default: None
```

The value can also be the path of a file, such as a [Docker Secret](../../getting-started/docker-secrets/).

## Git SSH key path

Sets the path of the private key for [SSH](../../advanced-features/git-monitoring/#ssh) repositories.

```text
            Argument: --git-ssh-key-path
Environment Variable: WATCHTOWER_GIT_SSH_KEY_PATH
                Type: String
             Default: None
```

## Git SSH known hosts

Sets the path of the `known_hosts` file for [SSH](../../advanced-features/git-monitoring/#ssh) repositories. The Watchtower image has no host keys, so SSH needs this file.

```text
            Argument: --git-ssh-known-hosts
Environment Variable: WATCHTOWER_GIT_SSH_KNOWN_HOSTS
                Type: String
             Default: None
```

## Git timeout

Sets how long a check for a new commit or a checkout can take, such as `30s` or `1m`. Watchtower exits at startup if the value is negative.

```text
            Argument: --git-timeout
Environment Variable: WATCHTOWER_GIT_TIMEOUT
                Type: Duration
             Default: 30s
```

Builds and Compose applies have a fixed limit of 30 minutes instead.

## Git CA bundle

Sets the path of a PEM file with extra CA certificates for Git over HTTPS. The Docker daemon's clone for a build doesn't use it.

```text
            Argument: --git-ca-bundle
Environment Variable: WATCHTOWER_GIT_CA_BUNDLE
                Type: String
             Default: None
```

## Git insecure skip TLS

Turns off the verification of certificates for Git over HTTPS. The Docker daemon's clone for a build still verifies them.

```text
            Argument: --git-insecure-skip-tls
Environment Variable: WATCHTOWER_GIT_INSECURE_SKIP_TLS
                Type: Boolean
             Default: false
```

## Git Dockerfile

Sets the default [Dockerfile path](../../advanced-features/git-monitoring/#nested-dockerfiles) relative to the build context, which is `Dockerfile` when empty.
The `com.centurylinklabs.watchtower.git-dockerfile` label overrides it for one container.

```text
            Argument: --git-dockerfile
Environment Variable: WATCHTOWER_GIT_DOCKERFILE
                Type: String
             Default: None
```

## Git context

Sets the default [subdirectory](../../advanced-features/git-monitoring/#nested-dockerfiles) of a repository to use as the build context, which is the whole repository when empty.
The `com.centurylinklabs.watchtower.git-context` label overrides it for one container.

```text
            Argument: --git-context
Environment Variable: WATCHTOWER_GIT_CONTEXT
                Type: String
             Default: None
```

## Git Compose stash

Keeps [local files](../../advanced-features/git-monitoring/#local-files) in a Compose project directory, such as an `.env` file that's neither in Git nor listed in `.gitignore`. Watchtower saves them before it checks out the new commit and writes them back afterward.
Without this option, it doesn't apply a project that has such files.

```text
            Argument: --git-compose-stash
Environment Variable: WATCHTOWER_GIT_COMPOSE_STASH
                Type: Boolean
             Default: false
```

## Compose project

Maps a Compose project to its directory inside Watchtower for a [local path context](../../advanced-features/git-monitoring/#local-path-context), as `name=/path`.
Repeat the argument for more entries, or separate the entries of the environment variable with newlines.

```text
            Argument: --compose-project
Environment Variable: WATCHTOWER_COMPOSE_PROJECT
                Type: String array
             Default: None
```
