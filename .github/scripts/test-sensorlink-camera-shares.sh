#!/usr/bin/env bash
# Use the v4l2loopback 0.15.4 module already loaded by the Linux media job.
# The test creates/removes only its own nodes: the simulated board's camera at
# video96, reserved below, and the share nodes the agent's own allocator picks.
# It does not load any module.
set -euo pipefail
if [[ "${GITHUB_ACTIONS:-}" != true || "${RUNNER_ENVIRONMENT:-}" != github-hosted || "$(uname -s)" != Linux ]]; then
  echo 'SensorLink camera sharing fixture requires the disposable GitHub-hosted Linux runner.' >&2
  exit 2
fi
cd "$(git rev-parse --show-toplevel)"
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
# The second list is what deriving pictures from the board's JPEG frames needs.
for element in v4l2src jpegdec videoconvert queue fdsink \
  fdsrc gdpdepay gdppay tee x264enc h264parse; do
  gst-inspect-1.0 "$element" > /dev/null
done
output="$(mktemp -d "${RUNNER_TEMP:?}/wendy-sensorlink-shares.XXXXXX")"
test_name=TestCameraShareTwoAppsReadASensorLinkCamera
# This invocation may reserve only an absent node. A unique, <=31-byte kernel
# label lets outer cleanup distinguish it from an unrelated/replacement camera.
if [[ -e /dev/video96 || -L /dev/video96 ]]; then
  echo 'Refusing to reserve an existing video96 node.' >&2
  exit 2
fi
camera_label="ci-lite-$(python3 -c 'import uuid; print(uuid.uuid4().hex[:12])')"
remove_camera() {
  sudo env GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted \
    python3 .github/scripts/cleanup-owned-lite-camera.py --label "$camera_label:camera"
}
cleanup() {
  result=$?
  trap - EXIT INT TERM
  set +e
  remove_camera || result=1
  rm -f "$output/"*.test
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

python3 - "$output" <<'PY'
import json
from pathlib import Path
import sys

out = Path(sys.argv[1]).resolve()
# No capture source takes a SensorLink camera's frames from the feed, so the
# camera is what its loopback node says it is: not one that is shared.
source = Path('go/internal/agent/services/sensorlink_camera_feed.go').resolve()
original = source.read_text()
before = '\t\treturn s.sensorFrames != nil && isSensorLinkCameraPath(path)'
if original.count(before) != 1:
    raise SystemExit('native-source-off: source mutation no longer identifies exactly one site: '
                     f'found {original.count(before)} of {before!r}')
replacement = out / 'native-source-off.go'
replacement.write_text(original.replace(before, '\t\treturn false && s.sensorFrames != nil && isSensorLinkCameraPath(path)'))
(out / 'native-source-off.json').write_text(json.dumps({'Replace': {str(source): str(replacement)}}))
PY
services=./go/internal/agent/services
go test -race -tags regression_camera_fixture -c -o "$output/services.test" "$services"
go test -race -tags regression_camera_fixture -overlay "$output/native-source-off.json" -c -o "$output/native-source-off.test" "$services"

run_fixture() {
  sudo env GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted WENDY_GSTREAMER_REQUIRED=1 WENDY_TEST_LITE_CAMERA_LABEL="$camera_label" \
    python3 .github/scripts/run-owned-media-test.py --timeout 180 -- \
    "$1" -test.run "^${test_name}\$" -test.v -test.count=1 -test.timeout=0
}
# expect PATTERN LOG: the log has a line matching the pattern, or say which is missing.
expect() {
  grep -q -- "$1" "$2" || { echo "Expected in $2: $1" >&2; exit 1; }
}

run_fixture "$output/services.test" | tee "$output/normal.log"
expect "^--- PASS: $test_name " "$output/normal.log"
if grep -Eq '^[[:space:]]*--- SKIP:' "$output/normal.log"; then
  echo 'The required SensorLink camera sharing regression was skipped' >&2
  exit 1
fi
# Each of the test's findings is on record, with the nodes and counts it had.
expect 'listed the SensorLink camera .* at /dev/video96 as sensorlink:' "$output/normal.log"
expect 'the hub captured [0-9]* frames from the feed' "$output/normal.log"
expect 'ci-app-native-frame shares /dev/video96 through /dev/video[0-9]* at ' "$output/normal.log"
expect 'ci-app-pixels-time shares /dev/video96 through /dev/video[0-9]* at ' "$output/normal.log"
expect 'ci-app-native-frame: [0-9]* of [0-9]* JPEG frames are, byte for byte, the frame the hub gave the frame number' "$output/normal.log"
expect 'ci-app-pixels-time: [0-9]* of [0-9]* pictures are 320x240 YUYV and show the frame' "$output/normal.log"
expect 'both apps streamed at once, each from its own node' "$output/normal.log"

# A run stopped at its deadline leaves its camera behind.
remove_camera
if run_fixture "$output/native-source-off.test" > "$output/native-source-off.log" 2>&1; then
  cat "$output/native-source-off.log"
  echo 'Regression did not reject native-source-off' >&2
  exit 1
fi
cat "$output/native-source-off.log"
expect "^--- FAIL: $test_name " "$output/native-source-off.log"
expect 'camera was not shared: only USB cameras are shared in this release' "$output/native-source-off.log"
echo "SensorLink camera sharing fixture logs: $output"
