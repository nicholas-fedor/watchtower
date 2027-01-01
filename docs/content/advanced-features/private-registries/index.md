---
title: Private Registries
weight: 11
---
To check and pull private images, Watchtower needs credentials for their registry. For a registry with a self-signed certificate or without TLS, see [Skip registry TLS verification](../../configuration/registry-and-authentication/#skip-registry-tls-verification) as well.

When a registry denies access to an image that a container already runs, Watchtower reports a failed pull for the container. Expired credentials can cause this. Docker Hub also denies access to a repository that no longer exists.

## Environment variables

For one registry, set the [`REPO_USER`](../../configuration/registry-and-authentication/#repo_user), [`REPO_PASS`](../../configuration/registry-and-authentication/#repo_pass), and [`REPO_REGISTRY`](../../configuration/registry-and-authentication/#repo_registry) environment variables:

```yaml
services:
  watchtower:
    image: nickfedor/watchtower
    environment:
      REPO_USER: USERNAME
      REPO_PASS: PASSWORD
      REPO_REGISTRY: REGISTRY_NAME
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
```

Replace the following:

- *`USERNAME`*: your user name for the registry.
- *`PASSWORD`*: your password for the registry. An account with two-factor authentication needs an access token instead.
- *`REGISTRY_NAME`*: the registry's host as it appears in the image name, such as `ghcr.io` or `registry.example.com:5000`. For Docker Hub, use `docker.io`.

{{< callout type="warning" >}}
Without `REPO_REGISTRY`, any registry that one of your images comes from can ask for these credentials and get them.

{{< /callout >}}

## Docker configuration file

A Docker configuration file, `config.json`, can have credentials for more than one registry.

### Sharing the host's file

`docker login REGISTRY_NAME` stores your credentials in `.docker/config.json` in your home directory. Mount that file at `/config.json`:

{{< tabs >}}

{{< tab name="Docker Compose" >}}

```yaml
services:
  watchtower:
    image: nickfedor/watchtower
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - HOME_DIR/.docker/config.json:/config.json
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}

```bash
docker run -d \
  --name watchtower \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v HOME_DIR/.docker/config.json:/config.json \
  nickfedor/watchtower
```

{{< /tab >}}

{{< /tabs >}}

Replace *`HOME_DIR`* with the absolute path of your home directory, such as `/home/dana`.

If `docker login` stored the credentials in a credential store of the host, such as the one of Docker Desktop, the file doesn't contain them. Create the file manually instead.

The file can also name [credential helpers](#credential-helpers) under `credsStore` or `credHelpers`. Update checks fail for a registry whose helper isn't in the Watchtower container.

### Creating the file manually

Save this file outside your `.docker` directory, because `docker login` keeps its own `config.json` there:

```json {filename="config.json"}
{
    "auths": {
        "REGISTRY_NAME": {
            "auth": "BASE64_CREDENTIALS"
        }
    }
}
```

Replace the following:

- *`REGISTRY_NAME`*: the registry's host as it appears in the image name, such as `registry.example.com` or `localhost:5000`. For Docker Hub, use `https://index.docker.io/v1/`.
- *`BASE64_CREDENTIALS`*: the output of this command, with your user name and password for the registry:

    ```bash
    printf '%s' 'USERNAME:PASSWORD' | base64 | tr -d '\n'
    ```

For Google Cloud, the user name is `_json_key` and the password is the content of the service account's key file:

```bash
printf '%s' "_json_key:$(cat gcloudauth.json)" | base64 | tr -d '\n'
```

Then mount the file at `/config.json` in the same way as [the host's file](#sharing-the-hosts-file), such as with `./config.json:/config.json`.

### Changing the file while Watchtower runs

A file mount keeps showing the original file after a program such as `docker login` replaces it. To let Watchtower see such changes, mount the directory that holds `config.json` and set the [`DOCKER_CONFIG`](../../configuration/registry-and-authentication/#docker_config) environment variable to it:

```yaml
services:
  watchtower:
    image: nickfedor/watchtower
    environment:
      DOCKER_CONFIG: /config
    volumes:
      - /etc/watchtower/config/:/config/
      - /var/run/docker.sock:/var/run/docker.sock
```

## Credential helpers

Some registries, such as Amazon ECR, issue short-lived credentials through a credential helper. The Watchtower image includes no helpers, so mount the helper's program into the container.

This example uses the [Amazon ECR credential helper](https://github.com/awslabs/amazon-ecr-credential-helper):

1. Build the helper into a volume named `helper`:

    ```bash
    docker run --rm \
      -e CGO_ENABLED=0 \
      -v helper:/go/bin \
      golang \
      go install github.com/awslabs/amazon-ecr-credential-helper/ecr-login/cli/docker-credential-ecr-login@latest
    ```

2. Create a `config.json` with the helper for your registry:

    ```json {filename="config.json"}
    {
        "credHelpers": {
            "REGISTRY_NAME": "ecr-login"
        }
    }
    ```

    Replace *`REGISTRY_NAME`* with the registry's host as it appears in the image name, such as `123456789012.dkr.ecr.us-east-1.amazonaws.com`.

3. Mount both, along with your AWS credentials:

    ```yaml
    services:
      watchtower:
        image: nickfedor/watchtower
        volumes:
          - /var/run/docker.sock:/var/run/docker.sock
          - ./config.json:/config.json
          - helper:/go/bin
          - HOME_DIR/.aws:/.aws:ro
        environment:
          - HOME=/
          - PATH=/go/bin

    volumes:
      helper:
        external: true
    ```

    Replace *`HOME_DIR`* with the absolute path of your home directory.

`credHelpers` can have an entry for each registry. For Docker Hub, use `https://index.docker.io/v1/` as the name. To use one helper for every registry without an entry, set `credsStore` to its name.

You can set the `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` environment variables instead of mounting `.aws`. On an EC2 instance with a role that can read the registry, you may not need either of them.
