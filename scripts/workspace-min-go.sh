#!/usr/bin/env bash
# Narrows go.work, in place, to the modules that support the minimum Go version.
#
# pkg/otel needs Go 1.26 (OpenTelemetry's fix for GO-2026-6975 does), and
# go.work must declare at least the highest version any of its modules does. Go
# 1.25.12 therefore refuses the whole workspace, not just that module. CI runs
# this before testing the other modules on the minimum version they declare.
#
# It edits a tracked file, so it is for CI checkouts; undo it locally with
# `git checkout go.work`.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
min="$(sed -nE 's/^go[[:space:]]+([0-9.]+).*/\1/p' "$root/go.mod")"

# sed, not `go work edit`: the older toolchain refuses to load the file at all.
sed -E -e "s/^go[[:space:]]+[0-9.]+/go $min/" -e '/^[[:space:]]*\.\/pkg\/otel[[:space:]]*$/d' \
  "$root/go.work" > "$root/go.work.tmp"
mv "$root/go.work.tmp" "$root/go.work"
echo "go.work narrowed to the modules that support Go $min (pkg/otel dropped)."
