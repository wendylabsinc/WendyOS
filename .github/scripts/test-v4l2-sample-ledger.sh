#!/usr/bin/env bash
# Existing Linux media job only, with its already-owned loopback module loaded.
set -euo pipefail
if [[ "${GITHUB_ACTIONS:-}" != true || "${RUNNER_ENVIRONMENT:-}" != github-hosted || "$(uname -s)" != Linux ]]; then
  echo 'Sample identity fixture requires the disposable hosted Linux media job.' >&2
  exit 2
fi
cd "$(git rev-parse --show-toplevel)"
: "${WENDY_SWIFT_E2E_TESTING_BIN:?Set up Swift E2E CLI before the camera fixture}"
test -x "$WENDY_SWIFT_E2E_TESTING_BIN"
if [[ ! -c /dev/v4l2loopback || "$(cat /sys/module/v4l2loopback/version)" != 0.15.4 || -e /dev/video96 || -L /dev/video96 ]]; then
  echo 'Require job-owned v4l2loopback 0.15.4 and absent video96.' >&2
  exit 2
fi
output="$(mktemp -d "${RUNNER_TEMP:?}/wendy-v4l2-ledger.XXXXXX")"
label="ci-lite-$(python3 -c 'import uuid; print(uuid.uuid4().hex[:12])'):camera"
drained=1
run_local_owned() {
  local timeout="$1" log="$2"
  shift 2
  local status=0
  "$WENDY_SWIFT_E2E_TESTING_BIN" owned-command --timeout "$timeout" \
    --timeout-message "Media fixture exceeded its ${timeout}-second wall deadline" \
    --stream-output --log "$log" -- "$@" || status=$?
  [[ -f "$log" ]] || return 125
  return "$status"
}
cleanup() {
  result=$?
  trap - EXIT INT TERM
  set +e
  if (( drained )); then
    sudo env GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted \
      "$WENDY_SWIFT_E2E_TESTING_BIN" lite-camera-cleanup --label "$label" || result=1
    rm -f "$output/"*.test
  else
    echo "Kernel test drain uncertain; retaining $output and owned node for disposable-job teardown." >&2
    result=1
  fi
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
python3 -m venv "$output/python"
run_local_owned 180 "$output/pip.log" \
  "$output/python/bin/python" -m pip install --disable-pip-version-check \
  'av==14.2.0' 'numpy==2.2.6' 'opencv-python-headless==4.12.0.88' 'onnx==1.19.1' 'onnxruntime==1.23.2'
run_local_owned 15 "$output/abi-build.log" \
  cc .github/scripts/fixtures/v4l2-ledger/abi.c -o "$output/abi"
run_local_owned 5 "$output/abi.log" \
  "$output/python/bin/python" .github/scripts/fixtures/v4l2-ledger/check_abi.py "$output/abi"
run_local_owned 15 "$output/decoder.log" \
  "$output/python/bin/python" .github/scripts/fixtures/v4l2-ledger/decoder_contract.py
grep -q H264_IDENTITY_REORDER_VERIFIED "$output/decoder.log"
run_local_owned 20 "$output/prepare.log" \
  "$output/python/bin/python" .github/scripts/fixtures/v4l2-ledger/journey.py prepare --fixture "$output/fixture"
"$WENDY_SWIFT_E2E_TESTING_BIN" media-source-mutations --suite v4l2-ledger \
  --repository "$PWD" --output "$output" > "$output/mutations.json"
tags=regression_campaign_runtime,regression_sample_ledger
go test -race -tags "$tags" -c -o "$output/normal.test" ./go/internal/agent/services
go test -race -tags "$tags" -overlay "$output/receipt-time.json" -c -o "$output/receipt-time.test" ./go/internal/agent/services
name=TestV4L2ExamplePredictionJoinsRecordedCameraPayload
run_fixture() {
  local test_binary="$1" log="$2" result=0
  drained=0
  sudo env GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted WENDY_V4L2_SAMPLE_LEDGER=1 \
    WENDY_V4L2_LEDGER_FIXTURE="$output/fixture" WENDY_V4L2_LEDGER_PYTHON="$output/python/bin/python" \
    WENDY_V4L2_LEDGER_JOURNEY="$PWD/.github/scripts/fixtures/v4l2-ledger/journey.py" \
    WENDY_V4L2_LEDGER_LABEL="$label" WENDY_V4L2_LEDGER_WORK="$output" \
    "$WENDY_SWIFT_E2E_TESTING_BIN" owned-command --timeout 55 \
    --timeout-message 'Media fixture exceeded its 55-second wall deadline' \
    --log "$log" -- "$test_binary" -test.run "^$name$" -test.v -test.count=1 -test.timeout=0 || result=$?
  sudo chown -- "$(id -u):$(id -g)" "$log" || result=125
  cat "$log" || result=125
  # Only an ordinary awaited test success/failure authorizes explicit cleanup.
  # Signals/watchdog/unknown failures retain the node for job-owned teardown.
  if (( result == 0 || result == 1 )); then drained=1; fi
  return "$result"
}
normal_status=0
run_fixture "$output/normal.test" "$output/normal.log" || normal_status=$?
[[ "$normal_status" == 0 ]]
grep -q "^--- PASS: $name " "$output/normal.log"
grep -q V4L2_SAMPLE_CAMERA_INDEX_JOIN_VERIFIED "$output/normal.log"
status=0
run_fixture "$output/receipt-time.test" "$output/receipt-time.log" || status=$?
[[ "$status" == 1 ]]
grep -q "^--- FAIL: $name " "$output/receipt-time.log"
grep -q 'V4L2 sample identity does not resolve in recorded camera index:' "$output/receipt-time.log"
if grep -Eq -- '--- SKIP:|WARNING: DATA RACE' "$output/normal.log" "$output/receipt-time.log"; then exit 1; fi
echo "Sample identity fixture logs: $output"
