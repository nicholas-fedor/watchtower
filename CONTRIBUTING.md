# Contributing

## Before you start

Outside contributors need an agreed issue before they open a pull request.

Open an [issue](https://github.com/nicholas-fedor/watchtower/issues/new/choose) before you write any code, or comment on one that already covers the problem.
Describe the change you have in mind and wait for a maintainer to agree to it.
Maintainers may close a pull request without review if it has no agreed issue.

Fixes for typos and broken links don't need an issue.
Report vulnerabilities as the [security policy](SECURITY.md) describes.

## Tools

Install the following tools to work on the code:

* [Go](https://go.dev/doc/install), in the version that `go.mod` requires or later
* A C compiler such as GCC, which Go's [race detector](https://go.dev/doc/articles/race_detector#Requirements) needs on Linux and Windows
* [Task](https://taskfile.dev/docs/installation), which runs the tasks in `Taskfile.yml`
* [Golangci-lint](https://golangci-lint.run/docs/welcome/install/local/), which lints and formats the code
* [betteralign](https://github.com/dkorunic/betteralign), which orders struct fields to reduce padding
* [Vale](https://docs.vale.sh/topics/installation), which checks the prose in the docs and Go comments
* [Docker](https://docs.docker.com/engine/install/), if you build images or run Watchtower

Install Vale with a package manager, since a build from `go install` can't download the grammar for Go comments.

The repository also has a [dev container](https://containers.dev/) for [VS Code](https://code.visualstudio.com/docs/devcontainers/containers) and [GitHub Codespaces](https://docs.github.com/en/codespaces/quickstart).
It has these tools except betteralign, Vale, and Docker.

## Getting the code

Before your first commit, set up [commit signing](https://docs.github.com/en/authentication/managing-commit-signature-verification/signing-commits), since the `main` branch requires signatures.

Clone your fork:

```bash
git clone git@github.com:USERNAME/watchtower.git
cd watchtower
```

Replace *`USERNAME`* with the GitHub account that holds your fork.

Run `task` from the repository root to list the available tasks.

## Linting and formatting

| Task        | What it does                                                                            |
|-------------|-----------------------------------------------------------------------------------------|
| `task fmt`  | Formats the code and reorders struct fields                                             |
| `task lint` | Runs Golangci-lint with automatic fixes and reports struct fields that are out of order |

To keep the field order of a struct, such as one that mirrors an external binary layout, add a `// betteralign:ignore` comment to the line of its opening brace.

### Prose

`task lint:prose` checks the whole repository with Vale and also reports alerts in older text.
To check the files you changed, install the styles once and pass the files to Vale:

```bash
task lint:prose:sync
vale --minAlertLevel=warning README.md CONTRIBUTING.md
```

CI checks the lines that a pull request adds and fails on a warning or an error.

## Testing

| Task               | What it does                                                                    |
|--------------------|---------------------------------------------------------------------------------|
| `task test`        | Runs the tests and writes a coverage profile                                    |
| `task test:race`   | Runs the tests with the race detector                                           |
| `task test:repeat` | Runs every package twice in shuffled order to find tests that affect each other |
| `task fuzz`        | Fuzzes one target after another and stops at the first input that fails         |

A failing test prints what Watchtower logged during the test.
Add `-v` to a `go test` command to see the output of passing tests too.

### Fuzzing

`task test` runs the seed inputs of the fuzz targets without fuzzing them.
When `task fuzz` finds an input that fails, Go saves it under `testdata/fuzz` in the package, and `go test` runs it from then on.

`task fuzz FUZZTIME=1m FUZZPKGS=./internal/registry/...` fuzzes each target of the registry packages for one minute.
The task list shows all variables with their defaults.

### Golden files

Some tests compare Watchtower's output with golden files in `testdata/` directories.
They fail when a change alters something users rely on, such as the `--help` output or the OpenAPI document of the HTTP API.
If you intended the change, regenerate the files and review the diff before you commit it:

```bash
task test:update-golden
```

### Template preview

The template preview in `tools/tplprev` is a separate module that can't import Watchtower.
It has generated copies of the following:

* The built-in notification templates
* The report methods that templates can call
* The container keys of the JSON and porcelain JSON output
* The names of the container states

After you change any of them in Watchtower, do the following:

1. Regenerate the copies with `task tplprev:gen`.
2. Update the preview module to match, then run `task tplprev:test` and `task tplprev:lint`.
3. Commit the copies and the module together.

### Mocks

[Mockery](https://vektra.github.io/mockery/latest/), configured in `build/mockery/mockery.yaml`, generates the mocks of Watchtower's interfaces.
After you change an interface, regenerate the mocks with `task mocks`.
The task deletes the mocks of removed interfaces and keeps the hand-written fakes in the `mocks` directories.
`task mocks:check` does the same and fails if the mocks differ from the committed ones.

## Building

| Task                    | What it does                                                                   |
|-------------------------|--------------------------------------------------------------------------------|
| `task build`            | Builds `bin/watchtower`                                                        |
| `task run -- --help`    | Runs Watchtower with the flags after `--`                                      |
| `task docker:build`     | Builds a Docker image named `watchtower` from your local files                 |
| `task release:snapshot` | Builds the binaries, archives, and images of a release without publishing them |

`task release:snapshot` needs [GoReleaser](https://goreleaser.com/getting-started/install/).
It builds a stable release, which also needs [Syft](https://github.com/anchore/syft), or a nightly one with `CONFIG=nightly`.

To build for another architecture, set Go's environment variables, such as the following ones for `arm/v7`:

```bash
GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -o watchtower-armhf
```

`build/docker/Dockerfile.self-github` builds an image from the `main` branch on GitHub instead of your local files.

## Documentation

The [README of the docs](docs/README.md) describes how to build the site and write a page.

### Placeholders

Examples follow the rules for [placeholders](https://developers.google.com/style/placeholders) and [example values](https://developers.google.com/style/examples) in Google's style guide for developer documentation:

* Write a placeholder in uppercase with `_` between words, and describe the value it stands for, such as *`API_TOKEN`* or *`WEBHOOK_ID`*. Don't start it with `MY_` or `YOUR_` or use a run of `x` characters.
* In prose, write it as italic code, such as `` *`PLACEHOLDER`* ``. In a code block, write it as plain text.
* Don't mark it with angle brackets, which Markdown can read as HTML and a shell as redirections. Don't write it as a variable such as `${USER}` either, since a shell or Docker Compose expands it.
* Explain each placeholder where it first appears, in a sentence that starts with *Replace*. Introduce a list of them with *Replace the following:* and keep the order in which they appear.
* Put the line *This output includes the following values:* before a list of the placeholders in example output.
* Use the domains `example.com`, `example.org`, and `example.net`, phone numbers from `+18005550100` to `+18005550199`, and the IP addresses of RFC 5737 and RFC 3849.
* A realistic made-up value is fine in example output and in text that explains a format.

## Pull requests

* Run `task fmt`, `task lint`, and `task test:race` first. CI runs the linter and the race detector on pull requests that change Go code.
* Write commit messages as [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/).
* Link the [agreed issue](#before-you-start) and any related issue in another fork or the upstream repository.

## Releases

This section is for maintainers.

The `release-nightly.yaml` workflow publishes a nightly release each day if the code changed since the last one.

A stable release starts with a tag.
From a clean `main` that matches `origin/main`, run the task for the part of the version to increase:

```bash
task tag:bump-patch # v1.2.3 to v1.2.4
task tag:bump-minor # v1.2.3 to v1.3.0
task tag:bump-major # v1.2.3 to v2.0.0
```

Once you confirm the version, the task pushes a signed tag that starts the `release-stable.yaml` workflow.
