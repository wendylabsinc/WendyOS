#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
GO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

usage() {
  echo "Usage: $0 --select | [--host <hostname/IP>] [arm64|aarch64|amd64|x86_64]"
  echo "  --host   Target device hostname or IP address"
  echo "  Default arch: arm64"
  exit 1
}

HOST=""
ARCH=""
wendy=(go -C "$GO_DIR" run ./cmd/wendy)
update=(device update)

if [[ $# -eq 1 && $1 == --select ]]; then
  shift
  wendy=("$GO_DIR/bin/wendy")
  echo "Looking for nearby Wendy agents..."
  devices=$("${wendy[@]}" discover --type lan --timeout 5s --json)
  selectors=$(jq -r '
    [.lanDevices[]?
     | select(.wendyLite != true and ((.os // "" | ascii_downcase) != "darwin"))
     | ((.hostname | select(. != "")) // .ipAddress) as $host
     | select(($host | type) == "string" and ($host | test("^[A-Za-z0-9._%:-]+$")) and .port > 0)
     | (if ($host | contains(":")) then "[" + $host + "]" else $host end)
       + ":" + (.port | tostring)]
    | unique[]' <<<"$devices")
  if [[ -z "$selectors" ]]; then
    echo "No Linux Wendy agents found on the local network." >&2
    exit 1
  fi
  choices=()
  while IFS= read -r selector; do choices+=("$selector"); done <<<"$selectors"
  PS3="Select the agent to update (Ctrl-C to cancel): "
  select HOST in "${choices[@]}"; do
    [[ -n "$HOST" ]] && break
    echo "Enter a number from the list." >&2
  done
  [[ -n "$HOST" ]] || exit 1
  info=$("${wendy[@]}" device info --read-only --device "$HOST" --json)
  # Linux agents can report their distribution ID (e.g. wendyos or ubuntu).
  platform=$(jq -r '[(.os // "" | ascii_downcase), (.cpuArchitecture // "")] | join("/")' <<<"$info")
  case "$platform" in
    darwin/*|macos/*|windows/*|/*) echo "Expected a Linux agent at $HOST (reported $platform)." >&2; exit 1 ;;
    */arm64|*/amd64) ARCH="${platform#*/}" ;;
    *) echo "Cannot build the Linux agent for $HOST (reported $platform)." >&2; exit 1 ;;
  esac
  # JSON mode verifies the agent restart and skips the optional OS update.
  update+=(--json)
fi

while [[ $# -gt 0 ]]; do
  case "$1" in
    --host)
      HOST="${2:?--host requires a value}"
      shift 2
      ;;
    arm64|aarch64|amd64|x86_64)
      ARCH="$1"
      shift
      ;;
    *)
      usage
      ;;
  esac
done

ARCH="${ARCH:-arm64}"
VERSION="${VERSION:-dev}"

case "$ARCH" in
  arm64|aarch64) GOARCH=arm64 ;;
  amd64|x86_64) GOARCH=amd64 ;;
esac

echo "Cross-compiling wendy-agent for linux/$GOARCH..."
make -C "$GO_DIR" VERSION="$VERSION" "build-agent-linux-$GOARCH"

if [[ -n "$HOST" ]]; then
  update+=(--device "$HOST")
fi

echo "Deploying to device via 'wendy device update'..."
"${wendy[@]}" "${update[@]}" --binary "$GO_DIR/bin/wendy-agent-linux-$GOARCH"
