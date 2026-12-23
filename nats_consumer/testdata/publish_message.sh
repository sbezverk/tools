#!/usr/bin/env bash

set -euo pipefail

usage() {
  cat <<'EOF'
Usage: publish_message.sh SUBJECT [MESSAGE ...]

Publish a message and wait for JetStream's publish acknowledgment. If MESSAGE
is omitted, a default message is sent. Pass '-' as MESSAGE to read stdin.
Set NATS_URL to override the server (default: nats://127.0.0.1:4222).

Examples:
  ./publish_message.sh bmp.route.peer1.ipv4
  ./publish_message.sh bmp.route.peer1.ipv4 '{"prefix":"192.0.2.0/24"}'
  cat update.json | ./publish_message.sh bmp.route.peer1.ipv4 -
EOF
}

if [[ $# -lt 1 ]]; then
  usage >&2
  exit 2
fi

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd -- "$script_dir/../.." && pwd)
cd "$repo_root"
exec go run "$script_dir/nats_admin.go" publish "$@"
