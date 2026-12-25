---
title: Migration Tool
weight: 2
---
Watchtower's `notify-upgrade` command converts legacy notification settings to a Shoutrrr URL for the [`notification-url`](../../../configuration/notifications/#notification-url) configuration option.

## Migration walkthrough

1. Run the command in the Watchtower container that has your legacy settings. Watchtower keeps running.

    The command reads the container's environment variables but not the arguments of its Watchtower process. If you set legacy options as command-line arguments, use a [temporary container](#without-a-running-container) instead.

    ```bash
    docker exec watchtower /watchtower notify-upgrade
    ```

2. The command writes the URL to a file in the container and logs a `docker cp` command with the container's ID and the file's name. It then waits for five minutes before it deletes the file. Run the `docker cp` command in a second terminal during that time.

    ```bash
    docker cp CONTAINER_ID:FILE_NAME ./watchtower-notifications.env
    ```

3. Set the `notification-url` configuration option to the URL in the file and remove all legacy options, including `notifications`. The `'` quotes keep YAML and the shell from changing the URL. In a Compose file, also write each `$` in the URL as `$$`.

    ```yaml {filename="docker-compose.yml"}
    services:
        watchtower:
            image: nickfedor/watchtower:latest
            environment:
                WATCHTOWER_NOTIFICATION_URL: 'gotify://gotify.example.com/TOKEN?skiptlsverify=Yes&title='
            volumes:
                - /var/run/docker.sock:/var/run/docker.sock
    ```

4. A URL can't contain these email options. If you used one, set its replacement:

    | Legacy option | Replacement |
    |:--------------|:------------|
    | [`notification-email-delay`](../../../configuration/notifications/#email-delay) | [`notifications-delay`](../../../configuration/notifications/#notifications-delay) |
    | [`notification-email-subjecttag`](../../../configuration/notifications/#email-subject-tag) | [`notification-title-tag`](../../../configuration/notifications/#notification-title-tag) |

## Without a running container

You can also run the command in a temporary container with your legacy settings.

Set environment variables with `-e` and put command-line arguments after `notify-upgrade`, such as `notify-upgrade --notifications gotify`.

```bash
docker run --rm \
  --name watchtower-notify-upgrade \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -e WATCHTOWER_NOTIFICATIONS=gotify \
  -e WATCHTOWER_NOTIFICATION_GOTIFY_URL="https://gotify.example.com/" \
  -e WATCHTOWER_NOTIFICATION_GOTIFY_TOKEN="TOKEN" \
  nickfedor/watchtower \
  notify-upgrade
```

Replace *`TOKEN`* with the application token from your Gotify server and `gotify.example.com` with your server's host name.

While the command waits for five minutes, run the `docker cp` command from its log in a second terminal. Then press Ctrl+C to stop the command and continue with step 3 of the [walkthrough](#migration-walkthrough).

## Troubleshooting

- **The `docker cp` command shows `<CONTAINER>`.** The command couldn't find its own container. Use the container's name instead.
- **The command doesn't write a file.** It exits with an error when a setting is missing or Shoutrrr rejects a URL. The error has the service or the position of the URL but never the URL itself.
- **The log shows `Failed to remove temporary file`.** Delete that file yourself, since it can contain your credentials.
