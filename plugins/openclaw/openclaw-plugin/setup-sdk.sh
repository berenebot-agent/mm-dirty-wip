#!/bin/sh
set -eu

if [ -e node_modules/openclaw ] && [ ! -L node_modules/openclaw ]; then
  printf 'Run npm ci first to clear the old OpenClaw dependency.\n' >&2
  exit 1
fi

sdk_dir=${OPENCLAW_SDK_DIR:-}
if [ -z "$sdk_dir" ]; then
  # Give the host its own npm prefix so its dependencies stay out of our lockfile.
  host_prefix="$PWD/node_modules/.openclaw-host"
  mkdir -p "$host_prefix"
  cp openclaw-host.package.json "$host_prefix/package.json"
  npm install --prefix "$host_prefix" --no-package-lock --no-fund
  sdk_dir="$host_prefix/node_modules/openclaw"
fi

if [ ! -f "$sdk_dir/openclaw.mjs" ]; then
  printf 'OpenClaw package not found at %s\n' "$sdk_dir" >&2
  exit 1
fi
sdk_dir=$(cd "$sdk_dir" && pwd -P)

ln -sfn "$sdk_dir" node_modules/openclaw
