---
title: Compose Jobs
weight: 7
---
Docker Compose 5.8.0 and later can declare [jobs](https://docs.docker.com/compose/how-tos/jobs/).
A job is a container that runs to completion, either on demand or on a cron schedule.
Docker Engine 29.10.0 and later runs jobs through its jobs extension, which is experimental and off by default.

## How Watchtower handles jobs

Docker Engine creates a new container for each run of a job. Watchtower leaves these containers and their images to the engine:

- Watchtower never updates or restarts a job's container, whatever its [container selection](../../getting-started/container-selection/) settings are. It recognizes the containers by the `com.docker.job.id` label.
- Watchtower doesn't pull images for jobs. To update a job, pull its image with `docker pull IMAGE`, where *`IMAGE`* is the job's image reference. The next run uses the new image.
- When Watchtower applies a [Git-monitored Compose project](../git-monitoring/#what-watchtower-applies), it updates the services and leaves the jobs out. To register a changed job, follow the steps in Compose's [Change a registered job](https://docs.docker.com/compose/how-tos/jobs/#change-a-registered-job).

## Backing up before an update

A backup has to finish before Watchtower stops the container.

### Run Watchtower after a backup job

When you start a job with `docker compose run`, Compose first runs the jobs it depends on. With `condition: service_completed_successfully`, the Watchtower job doesn't start when the backup job fails.

This example backs up the `app` service's volume with [offen/docker-volume-backup](https://offen.github.io/docker-volume-backup/) and then runs Watchtower once:

```yaml
services:
  app:
    image: IMAGE
    volumes:
      - appdata:/data

jobs:
  backup:
    image: offen/docker-volume-backup:v2
    entrypoint: ["backup"]
    labels:
      com.centurylinklabs.watchtower.enable: "false"
    volumes:
      - appdata:/backup/appdata:ro
      - ./backups:/archive
    triggers:
      manual: true

  watchtower:
    image: nickfedor/watchtower:latest
    command: ["--run-once"]
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
    depends_on:
      backup:
        condition: service_completed_successfully
    triggers:
      manual: true

volumes:
  appdata:
```

Replace *`IMAGE`* with the image of the service you want to back up.

Start the chain from the project directory:

```bash
docker compose run watchtower
```

To run the chain on a schedule, start it from the host. This crontab entry runs it every night at 03:00:

```text
0 3 * * * docker compose --project-directory PROJECT_DIR run watchtower
```

Replace *`PROJECT_DIR`* with the absolute path of the Compose project.

About this example:

- Give the `watchtower` job no `schedule` of its own. Docker Engine ignores `depends_on` when it fires a scheduled job, so a scheduled Watchtower job wouldn't wait for the backup. A scheduled job whose `depends_on` names another job also makes `docker compose up` fail with a `no such service` error.
- By default, the offen image runs its own scheduler. `entrypoint: ["backup"]` makes it run one backup and exit instead.
- A job that runs as another job's dependency is an ordinary container without the `com.docker.job.id` label, and it's left stopped after each run. The `com.centurylinklabs.watchtower.enable: "false"` label keeps a Watchtower that includes stopped containers from recreating or starting it.
- Watchtower runs with the [Run once](../../configuration/scheduling/#run-once) configuration option, so it exits after one update session.

{{< callout type="info" >}}
offen archives the volume while `app` is running. For a database, follow offen's documentation, which describes how to dump the database or stop its container during the backup.

{{< /callout >}}

### Back up one container with a pre-update hook

A [pre-update lifecycle hook](../lifecycle-hooks/#database-backup-and-migration) can run a backup script inside the container right before Watchtower stops it. If the script fails, Watchtower doesn't update the container.
