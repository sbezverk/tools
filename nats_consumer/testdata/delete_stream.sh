#!/usr/bin/env bash

set -euo pipefail

usage() {
  cat <<'EOF'
Usage: delete_stream.sh STREAM

Delete the named JetStream stream, including its stored messages and consumers.
Set NATS_URL to override the server (default: nats://127.0.0.1:4222).

Example:
  ./delete_stream.sh ROUTES
EOF
}

if [[ $# -ne 1 ]]; then
  usage >&2
  exit 2
fi

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd -- "$script_dir/../.." && pwd)
cd "$repo_root"
exec go run "$script_dir/nats_admin.go" delete "$@"
