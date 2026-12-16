#!/bin/sh
# packaging/check-discovery-drift.sh — CI tripwire for the Discovery OS
# recipe (Wave 3A).
#
# The root Dockerfile builds the Discovery OS initramfs by inlining the
# frozen recipe from discovery/Dockerfile.discovery (that file is FROZEN and
# must never be edited; the root Dockerfile must never silently diverge from
# it either). This script extracts the inlined region from the root
# Dockerfile — delimited by the BEGIN/END marker comments around it — and
# compares it, line for line, against the frozen recipe. The only tolerated
# difference is the COPY source prefix: the frozen recipe builds with
# discovery/ as its context (`COPY init scan.sh fastfarm-ready.sh
# default.script ...`), while the root Dockerfile builds from the repo root,
# so its COPY carries the `discovery/` prefix.
#
# If discovery/Dockerfile.discovery ever changes, this check fails and a
# human must reconcile the root Dockerfile — that is the point of the
# tripwire.
#
# Usage: sh packaging/check-discovery-drift.sh [dockerfile] [frozen-recipe]
# (defaults: Dockerfile discovery/Dockerfile.discovery). Run from the repo
# root. Exits non-zero on drift.

set -eu

ROOT_DOCKERFILE="${1:-Dockerfile}"
FROZEN_RECIPE="${2:-discovery/Dockerfile.discovery}"

BEGIN_MARKER='# BEGIN frozen discovery recipe'
END_MARKER='# END frozen discovery recipe'

fail() {
    echo "discovery recipe drift check: FAIL" >&2
    echo "$@" >&2
    exit 1
}

[ -f "$ROOT_DOCKERFILE" ] || fail "$ROOT_DOCKERFILE not found (run from the repo root)"
[ -f "$FROZEN_RECIPE" ] || fail "$FROZEN_RECIPE not found"

# The frozen recipe must keep shipping the scripts the initramfs is built
# from; the root Dockerfile COPYs the same four files.
for f in discovery/init discovery/scan.sh discovery/fastfarm-ready.sh \
    discovery/default.script; do
    [ -f "$f" ] || fail "required discovery script missing: $f"
done

# The root Dockerfile must delimit the inlined region with the markers.
grep -q "$BEGIN_MARKER" "$ROOT_DOCKERFILE" ||
    fail "no '$BEGIN_MARKER' marker in $ROOT_DOCKERFILE — the inlined Discovery recipe region is missing or its markers were renamed"
grep -q "$END_MARKER" "$ROOT_DOCKERFILE" ||
    fail "no '$END_MARKER' marker in $ROOT_DOCKERFILE"

# Extract the frozen recipe body: everything from the builder stage's FROM
# up to (not including) the final FROM scratch.
frozen_body() {
    awk '
        /^FROM .*alpine:3\.20 AS builder$/ { inblock = 1; next }
        /^FROM scratch$/                 { inblock = 0 }
        inblock                          { print }
    ' "$FROZEN_RECIPE"
}

# Extract the inlined region from the root Dockerfile (marker lines excluded).
root_body() {
    awk -v begin="$BEGIN_MARKER" -v end="$END_MARKER" '
        index($0, begin) == 1 { inblock = 1; next }
        index($0, end) == 1   { inblock = 0 }
        inblock               { print }
    ' "$ROOT_DOCKERFILE"
}

tmp_frozen=$(mktemp)
tmp_root=$(mktemp)
tmp_diff=$(mktemp)
trap 'rm -f "$tmp_frozen" "$tmp_root" "$tmp_diff"' EXIT

# Normalize: the tolerated COPY-prefix difference, then drop blank lines so
# incidental spacing around the markers cannot mask or fake drift.
frozen_body | grep -v '^[[:space:]]*$' >"$tmp_frozen"
root_body \
    | sed 's|^COPY discovery/init discovery/scan\.sh discovery/fastfarm-ready\.sh discovery/default\.script /discovery/$|COPY init scan.sh fastfarm-ready.sh default.script /discovery/|' \
    | grep -v '^[[:space:]]*$' >"$tmp_root"

if [ ! -s "$tmp_frozen" ]; then
    fail "extracted empty recipe from $FROZEN_RECIPE — did the frozen file's structure change?"
fi

if diff -u "$tmp_frozen" "$tmp_root" >"$tmp_diff" 2>&1; then
    echo "discovery recipe drift check: OK ($ROOT_DOCKERFILE matches $FROZEN_RECIPE)"
    exit 0
fi

cat "$tmp_diff" >&2
fail "$ROOT_DOCKERFILE has drifted from the frozen recipe in $FROZEN_RECIPE.
Reconcile the inlined region (between the BEGIN/END markers) with the frozen
file — do NOT edit the frozen file."