---
title: Signal Notifications
weight: 1
---
Watchtower sends Signal messages through Shoutrrr's [Signal service](https://shoutrrr.nickfedor.com/services/signal/). It needs a Signal API server with a registered Signal account, such as [signal-cli-rest-api](https://github.com/bbernhard/signal-cli-rest-api) or [secured-signal-api](https://github.com/codeshelldev/secured-signal-api).

## Example

{{< tabs >}}

{{< tab name="Docker Compose" >}}
```yaml
services:
  watchtower:
    image: nickfedor/watchtower:latest
    environment:
      WATCHTOWER_NOTIFICATION_URL: signal://localhost:8080/+18005550100/+18005550101
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
```

{{< /tab >}}

{{< tab name="Docker CLI" >}}
```bash
docker run -d \
  --name watchtower \
  -v /var/run/docker.sock:/var/run/docker.sock \
  nickfedor/watchtower \
  --notification-url "signal://localhost:8080/+18005550100/+18005550101"
```

{{< /tab >}}

{{< /tabs >}}

The example sends from `+18005550100` to `+18005550101` through a Signal API server on `localhost:8080`. Replace the first number with your registered Signal number and the second with the number to send to.

## URL format

```text
signal://[USERNAME:PASSWORD@]HOST[:PORT]/SOURCE_PHONE/RECIPIENT[/RECIPIENT...]
```

- *`USERNAME`*: the user name for HTTP Basic Authentication (optional)
- *`PASSWORD`*: the password for HTTP Basic Authentication (optional)
- *`HOST`*: the host name or IP address of the Signal API server
- *`PORT`*: the port of the Signal API server (default: 8080)
- *`SOURCE_PHONE`*: the sender's Signal phone number with its country code, as in `+18005550100`
- *`RECIPIENT`*: the recipient's phone number or a group ID in the form `group.GROUP_ID`

You can add these parameters to the URL after a `?`:

- `disabletls=yes` connects through HTTP instead of HTTPS. Don't use it on a network you don't trust.
- `token=API_TOKEN` sends *`API_TOKEN`* as a bearer token.

This URL sends to two phone numbers and a group through a server without TLS:

```text
signal://localhost:8080/+18005550100/+18005550101/+18005550102/group.GROUP_ID?disabletls=yes
```
