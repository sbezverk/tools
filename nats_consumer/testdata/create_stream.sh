#!/usr/bin/env bash

set -euo pipefail

usage() {
  cat <<'EOF'
Usage: create_stream.sh STREAM SUBJECT [SUBJECT ...]

Create a JetStream stream that captures the supplied subject filters.
Set NATS_URL to override the server (default: nats://127.0.0.1:4222).

Example:
  ./create_stream.sh ROUTES 'bmp.route.*.ipv4' 'bmp.route.*.ipv6'
EOF
}

if [[ $# -lt 2 ]]; then
  usage >&2
  exit 2
fi

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd -- "$script_dir/../.." && pwd)
cd "$repo_root"
exec go run "$script_dir/nats_admin.go" create "$@"
