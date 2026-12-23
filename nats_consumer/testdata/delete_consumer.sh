#!/usr/bin/env bash

set -euo pipefail

usage() {
  cat <<'EOF'
Usage: delete_consumer.sh STREAM DURABLE_CONSUMER

Delete the named durable JetStream consumer from a stream.
Set NATS_URL to override the server (default: nats://127.0.0.1:4222).

Example:
  ./delete_consumer.sh ROUTES route-processor
EOF
}

if [[ $# -ne 2 ]]; then
  usage >&2
  exit 2
fi

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd -- "$script_dir/../.." && pwd)
cd "$repo_root"
exec go run "$script_dir/nats_admin.go" delete-consumer "$@"
