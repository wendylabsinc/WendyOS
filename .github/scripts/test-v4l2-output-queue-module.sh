#!/usr/bin/env bash
# Replace only the already job-owned module; retain the candidate for every
# existing media consumer and the workflow's final always() module cleanup.
set -euo pipefail
if [[ "${GITHUB_ACTIONS:-}" != true || "${RUNNER_ENVIRONMENT:-}" != github-hosted || "${WENDY_LOOPBACK_JOB_OWNED:-}" != 1 || "$(uname -s)" != Linux ]]; then
  echo 'Output queue comparison requires the disposable hosted media job and its owned loaded module.' >&2
  exit 2
fi
cd "$(git rev-parse --show-toplevel)"
: "${WENDY_SWIFT_E2E_TESTING_BIN:?Set up Swift E2E CLI before the module comparison}"
test -x "$WENDY_SWIFT_E2E_TESTING_BIN"
source="$(realpath "${1:?exact upstream checkout required}")"
builder="$(realpath "${2:?exact Builder checkout required}")"
if [[ ! -c /dev/v4l2loopback || "$(cat /sys/module/v4l2loopback/version)" != 0.15.4 ]]; then
  echo 'Expected the original job-owned v4l2loopback 0.15.4 module.' >&2
  exit 2
fi
if [[ -e /dev/video200 || -L /dev/video200 ]]; then
  echo 'Refusing an existing output queue fixture node.' >&2
  exit 2
fi
output="$(mktemp -d "${RUNNER_TEMP:?}/wendy-output-queue.XXXXXX")"
trap 'rm -f "$output/services.test"' EXIT
"$WENDY_SWIFT_E2E_TESTING_BIN" v4l2-module-provenance "$source" "$builder" "$output/provenance.json"
go test -race -tags regression_camera_fixture -c -o "$output/services.test" ./go/internal/agent/services
"$WENDY_SWIFT_E2E_TESTING_BIN" v4l2-module-provenance --mode record-build \
  "$output/fixture.json" "$PWD" "$output/services.test"
selection='^TestIPCameraOutputQueueLifecycle$'
run_queue() {
  local timeout="$1" log="$2"
  shift 2
  local status=0
  sudo env GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted WENDY_IPCAM_DELIVERY_DIAGNOSTIC=output-queue-lifecycle \
    "$WENDY_SWIFT_E2E_TESTING_BIN" owned-command --timeout "$timeout" \
    --timeout-message "Media fixture exceeded its ${timeout}-second wall deadline" \
    --log "$log" -- "$output/services.test" "$@" || status=$?
  sudo chown -- "$(id -u):$(id -g)" "$log" || return 125
  return "$status"
}
# Preserve both modules' actual bytes and kernel ABI identity without putting
# binaries in the artifact. The workflow loaded this original module itself.
record_module() {
  "$WENDY_SWIFT_E2E_TESTING_BIN" v4l2-module-provenance --mode record-module \
    "$source/v4l2loopback.ko" "$output/$1-module.json"
}
record_module original
status=0
run_queue 25 "$output/original.log" -test.run "$selection" -test.v -test.count=1 -test.timeout=0 || status=$?
cat "$output/original.log"
if [[ "$status" != 1 ]] || ! grep -q 'OUTPUT_QUEUE_CONTRACT:' "$output/original.log" || ! grep -q '^--- FAIL: TestIPCameraOutputQueueLifecycle ' "$output/original.log"; then
  echo 'Original module did not fail at the required output completion boundary.' >&2
  exit 1
fi
if grep -Eq -- '--- SKIP:|WARNING: DATA RACE|panic:|test timed out|OUTPUT_QUEUE_LIFECYCLE_VERIFIED' "$output/original.log"; then
  echo 'Original module comparison produced invalid failure evidence.' >&2
  exit 1
fi
if [[ -e /dev/video200 || -L /dev/video200 ]]; then
  echo 'Original fixture node cleanup is unproven; refusing module replacement.' >&2
  exit 1
fi
# The guardian has returned an ordinary Go test failure and the owned node is
# gone. rmmod still refuses any remaining active users rather than forcing them.
sudo rmmod v4l2loopback
if [[ -d /sys/module/v4l2loopback ]]; then
  echo 'Original module remained loaded.' >&2
  exit 1
fi
make -C "$source" clean > "$output/clean.log" 2>&1
"$WENDY_SWIFT_E2E_TESTING_BIN" v4l2-module-provenance --mode apply-patches \
  "$source" "$output/provenance.json"
"$WENDY_SWIFT_E2E_TESTING_BIN" v4l2-module-provenance --mode verify-patched \
  "$source/v4l2loopback.c" "$output/provenance.json"
# Match the shared Builder recipe's MAKE_TARGETS; never compile a different
# driver only for the tests or install it into the runner's module tree.
make -C "$source" v4l2loopback.ko > "$output/candidate-build.log" 2>&1
record_module candidate
sudo insmod "$source/v4l2loopback.ko" devices=0 exclusive_caps=1
sudo udevadm settle --timeout=10
test -c /dev/v4l2loopback
status=0
run_queue 25 "$output/candidate.log" -test.run "$selection" -test.v -test.count=1 -test.timeout=0 || status=$?
cat "$output/candidate.log"
if [[ "$status" != 0 ]] || ! grep -q '^--- PASS: TestIPCameraOutputQueueLifecycle ' "$output/candidate.log" || ! grep -q 'OUTPUT_QUEUE_LIFECYCLE_VERIFIED' "$output/candidate.log"; then
  echo 'Candidate did not satisfy the actual output queue lifecycle.' >&2
  exit 1
fi
if grep -Eq -- '--- SKIP:|WARNING: DATA RACE' "$output/candidate.log" || [[ -e /dev/video200 || -L /dev/video200 ]]; then
  echo 'Candidate evidence or owned node cleanup is invalid.' >&2
  exit 1
fi
status=0
sudo env GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted WENDY_LOOPBACK_JOB_OWNED=1 WENDY_OUTPUT_QUEUE_COMPATIBILITY=1 \
  "$WENDY_SWIFT_E2E_TESTING_BIN" owned-command --timeout 45 \
  --timeout-message 'Media fixture exceeded its 45-second wall deadline' \
  --log "$output/compatibility.log" -- \
  "$output/services.test" -test.run '^TestV4L2OutputQueueCompatibility$' -test.v -test.count=1 -test.timeout=0 || status=$?
sudo chown -- "$(id -u):$(id -g)" "$output/compatibility.log"
cat "$output/compatibility.log"
if [[ "$status" != 0 ]] || ! grep -q '^--- PASS: TestV4L2OutputQueueCompatibility ' "$output/compatibility.log" ||
  ! grep -q 'OUTPUT_SUSTAIN_VERIFIED' "$output/compatibility.log" ||
  ! grep -q 'OUTPUT_TIMEOUT_IMAGE_VERIFIED' "$output/compatibility.log" ||
  [[ $(grep -c 'OUTPUT_RESTART_PHASE_VERIFIED' "$output/compatibility.log") != 5 ]] ||
  ! grep -q 'OUTPUT_QUEUE_COMPATIBILITY_VERIFIED' "$output/compatibility.log"; then
  echo 'Candidate did not satisfy real timer, timeout-image and concurrent restart compatibility.' >&2
  exit 1
fi
if grep -Eq -- '--- SKIP:|WARNING: DATA RACE|panic:|test timed out|DRAIN_UNKNOWN' "$output/compatibility.log" || [[ -e /dev/video200 || -L /dev/video200 ]]; then
  echo 'Compatibility evidence or owned node cleanup is invalid.' >&2
  exit 1
fi
echo "OUTPUT_QUEUE_MODULE_COMPARISON_VERIFIED logs=$output; actual timer/restart compatibility passed; existing decoded/shared consumer gates remain required"
