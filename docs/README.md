# Watchtower documentation

This directory is the source of Watchtower's documentation site at <https://watchtower.nickfedor.com/>.
[Hugo](https://gohugo.io/) builds the site with the [Hextra](https://github.com/imfing/hextra) theme.

## Prerequisites

- [Hugo Extended](https://gohugo.io/installation/) v0.146 or later
- [Go](https://go.dev/), which Hugo Modules and the template preview need
- [Task](https://taskfile.dev/)

## Local development

Run the tasks from the repository's root.

```bash
task docs
```

The task builds the template preview and serves the site at <http://localhost:1313/>.
`task docs:build` writes the site to `docs/public/` instead.

To preview the published site with this checkout as `nightly`:

```bash
task docs:preview:build
task docs:preview:serve
```

The preview runs at <http://localhost:1314/>.

## Layout

| Path            | Contents                                                        |
|-----------------|-----------------------------------------------------------------|
| `content/`      | The pages                                                       |
| `layouts/`      | The site's shortcodes and its overrides of the theme's partials |
| `assets/`       | The site's styles and the version selector's script             |
| `static/`       | Images, icons, and the template preview's form                  |
| `root/`         | The pages at the site's root, outside every version             |
| `hugo.yaml`     | The site's configuration                                        |
| `go.mod`        | The theme's version, as a Hugo Module                           |
| `docker-hub.md` | The text of the Docker Hub overview page, copied there by hand  |

## Writing pages

Each page is a bundle.

| Kind    | Path                                | Front matter                                     |
|---------|-------------------------------------|--------------------------------------------------|
| Section | `content/<section>/_index.md`       | `title`, `weight`, `type: docs`, `cascade.type`  |
| Page    | `content/<section>/<page>/index.md` | `title` and `weight`                             |

- A page has no top-level heading. The theme renders the `title`.
- A new page needs a card in its section's `_index.md`.
- Use the theme's shortcodes for callouts, tabs, and cards.
- Write links between pages as relative links, such as `../../configuration/scheduling/#schedule`. Each version has its own directory, so a link that starts with `/` leaves the version.
- Follow the [placeholder rules](../CONTRIBUTING.md#placeholders) in examples.
- Label a code block with the `filename` attribute, such as `{filename="docker-compose.yml"}` after the language.

## Versions

The published site keeps one directory for each version, such as `nightly/` or `v1.26.0/`, beside a `versions.json` that lists them.
The `cf-pages` branch holds that tree and Cloudflare Pages deploys the branch unchanged.

The Publish Documentation workflow builds the site and pushes it to `cf-pages`.
A push to `main` rebuilds `nightly`.
A release publishes its own version and the newest release is also published as `latest`.

MkDocs built the versions up to v1.25.1, which stay on the site unchanged.

## Template preview

The `template-preview` shortcode embeds the notification template preview.
`task docs:gen` builds its `tplprev.wasm` and `wasm_exec.js` files from `tools/tplprev` into `static/` and Git ignores both.
The tasks that build the site run it first.
