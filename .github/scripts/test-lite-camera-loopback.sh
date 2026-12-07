#!/usr/bin/env bash
# Use the v4l2loopback 0.15.4 module already loaded by the Linux media job.
# This script creates/removes only its test node; it does not load any module.
set -euo pipefail
if [[ "${GITHUB_ACTIONS:-}" != true || "${RUNNER_ENVIRONMENT:-}" != github-hosted || "$(uname -s)" != Linux ]]; then
  echo 'Lite kernel camera fixture requires the disposable GitHub-hosted Linux runner.' >&2
  exit 2
fi
cd "$(git rev-parse --show-toplevel)"
: "${WENDY_SWIFT_E2E_TESTING_BIN:?Set up Swift E2E CLI before the camera fixture}"
test -x "$WENDY_SWIFT_E2E_TESTING_BIN"
if [[ ! -c /dev/v4l2loopback ]]; then
  echo 'Expected the owned v4l2loopback control device at /dev/v4l2loopback; the media module setup did not complete.' >&2
  exit 2
fi
if ! module_version="$(cat /sys/module/v4l2loopback/version 2>/dev/null)"; then
  echo 'Cannot read the loaded v4l2loopback module version; refusing the kernel camera fixture.' >&2
  exit 2
fi
if [[ "$module_version" != 0.15.4 ]]; then
  printf 'Expected v4l2loopback module version 0.15.4; found <%s>. Build the exact pinned checkout without its .gitversion development marker before loading it.\n' "$module_version" >&2
  exit 2
fi
for element in v4l2src jpegdec videoconvert fdsink; do
  gst-inspect-1.0 "$element" > /dev/null
done
output="$(mktemp -d "${RUNNER_TEMP:?}/wendy-lite-camera.XXXXXX")"
test_name=TestLiteCameraDeliversDecodedPixelsThroughKernelLoopback
# This invocation may reserve only an absent node. A unique, <=31-byte kernel
# label lets outer cleanup distinguish it from an unrelated/replacement camera.
if [[ -e /dev/video96 || -L /dev/video96 ]]; then
  echo 'Refusing to reserve an existing video96 node.' >&2
  exit 2
fi
label_uuid=$(</proc/sys/kernel/random/uuid)
camera_label="ci-lite-${label_uuid//-/}"
camera_label="${camera_label:0:20}"
cleanup() {
  result=$?
  trap - EXIT INT TERM
  set +e
  sudo env GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted \
    "$WENDY_SWIFT_E2E_TESTING_BIN" lite-camera-cleanup --label "$camera_label:camera" || result=1
  rm -f "$output/"*.test
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
go test -race -c -o "$output/mcusource.test" ./go/internal/agent/mcusource

"$WENDY_SWIFT_E2E_TESTING_BIN" media-source-mutations --suite lite-camera \
  --repository "$PWD" --output "$output" > "$output/mutations.json"
for control in combined-setup-budget no-kernel-pixels; do
  go test -race -overlay "$output/$control.json" -c -o "$output/$control.test" ./go/internal/agent/mcusource
done

run_fixture() {
  local log="$2" result=0
  "$WENDY_SWIFT_E2E_TESTING_BIN" go2-owned-command --timeout 45 --log "$log" -- \
    sudo -n env GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted \
    WENDY_LITE_CAMERA_LOOPBACK=1 WENDY_TEST_LITE_CAMERA_LABEL="$camera_label" \
    "$1" -test.run "^${test_name}$" -test.v -test.count=1 -test.timeout=0 || result=$?
  cat "$log" || return 125
  return "$result"
}
run_fixture "$output/mcusource.test" "$output/normal.log"
grep -q "^--- PASS: $test_name " "$output/normal.log"
if grep -q '^--- SKIP:' "$output/normal.log"; then exit 1; fi
for control in combined-setup-budget no-kernel-pixels; do
  if run_fixture "$output/$control.test" "$output/$control.log"; then
    echo "Lite kernel camera fixture did not reject $control" >&2
    exit 1
  fi
  grep -q "^--- FAIL: $test_name " "$output/$control.log"
done
grep -q 'Lite stream ended before kernel camera became live:' "$output/combined-setup-budget.log"
grep -q 'V4L2 consumer did not decode ten frames:' "$output/no-kernel-pixels.log"
echo "Lite camera fixture logs: $output"
