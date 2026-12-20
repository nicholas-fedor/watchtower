#!/bin/bash
# Assembles a local preview of the published site in docs/public. It copies the
# cf-pages branch from origin, which holds every published version, and builds
# this checkout over its nightly version and its site-root pages.
#
# Serve it with `task docs:preview:serve` on http://localhost:1314.

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$repo_root/docs"

echo "Fetching cf-pages from origin..."
git fetch --quiet origin cf-pages

rm -rf public
mkdir public
# git archive packs only the current directory's part of the branch, so it runs from the repository's root.
git -C "$repo_root" archive FETCH_HEAD | tar -C public -xf -
cp -R site-root/. public/

rm -rf public/nightly
HUGO_PARAMS_VERSIONING_VERSION=nightly hugo --gc --minify \
    --baseURL http://localhost:1314/nightly/ --destination public/nightly
