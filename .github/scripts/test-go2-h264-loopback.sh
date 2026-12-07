#!/usr/bin/env bash
# Existing Linux media job only, with its already-owned v4l2loopback module.
# Synthetic H264 proves decoder/kernel/OCI mechanics, not physical firmware.
set -euo pipefail
if [[ ${GITHUB_ACTIONS:-} != true || ${RUNNER_ENVIRONMENT:-} != github-hosted || $(uname -s) != Linux ]]; then
  echo 'Go2 H264 fixture requires the disposable hosted Linux media job.' >&2
  exit 2
fi
cd "$(git rev-parse --show-toplevel)"
if [[ ${1:-} == --inside ]]; then
  [[ $EUID == 0 && $# == 4 ]]
  [[ $(readlink /proc/self/ns/pid) != "$4" ]]
  # Private runtime paths prevent the disposable daemon/shims from sharing
  # host sockets. No host service or network configuration is changed.
  mount --make-rprivate /
  mount -t tmpfs -o mode=755 tmpfs /run
  export XDG_RUNTIME_DIR=/run/go2-runtime
  mkdir -m700 "$XDG_RUNTIME_DIR"
  export WENDY_GO2_H264_KERNEL=1 WENDY_GO2_CAPTURE_BINARY=$3
  bash .github/scripts/test-containerd-regressions.sh "$2" '^TestGo2H264KernelServiceAndContainerDelivery$'
  exit
fi
[[ $# == 0 ]]
[[ -c /dev/v4l2loopback && $(cat /sys/module/v4l2loopback/version) == 0.15.4 ]]
[[ ! -e /dev/video128 && ! -L /dev/video128 ]]
for command in go sudo unshare timeout containerd ctr runc busybox ldd gst-launch-1.0 swift; do command -v "$command" >/dev/null; done
for element in videotestsrc x264enc h264parse avdec_h264 videoconvert fdsrc fdsink; do gst-inspect-1.0 "$element" >/dev/null; done
swift build --package-path swift/WendyE2ETests --product swift-e2e-testing
swift build --package-path swift/WendyE2ETests --product wendy-e2e-process
swift_bin_path=$(swift build --package-path swift/WendyE2ETests --show-bin-path)
swift_cli="$swift_bin_path/swift-e2e-testing"
[[ -x $swift_cli && -x "$swift_bin_path/wendy-e2e-process" ]]
output=$(mktemp -d "${RUNNER_TEMP:?}/wendy-go2-h264.XXXXXX")
trap 'rm -f "$output/"*.test; echo "Go2 H264 logs: $output"' EXIT
export WENDY_GO2_DECODE_FIXTURE=1 WENDY_GO2_RECORDED_DECODE_FIXTURE=1
run_owned() {
  local timeout="$1" log="$2" result=0
  shift 2
  "$swift_cli" go2-owned-command --timeout "$timeout" --log "$log" -- "$@" || result=$?
  cat "$log" || return 125
  return "$result"
}
run_owned 180 "$output/generated.log" \
  go test -race ./go/internal/agent/ros2camera \
  -run '^Test(Go2ResolutionH264DecodesGeneratedPixels|RecordedGo2ReplayDecodesInterFrames)$' \
  -v -count=1
grep -q '^--- PASS: TestGo2ResolutionH264DecodesGeneratedPixels ' "$output/generated.log"
grep -q '^--- PASS: TestRecordedGo2ReplayDecodesInterFrames ' "$output/generated.log"
CGO_ENABLED=0 go test -tags regression_go2_h264 -c ./go/internal/agent/services -o "$output/capture.test"
CGO_ENABLED=0 go test -tags regression_go2_h264 -c ./go/internal/agent/containerd -o "$output/normal.test"
"$swift_cli" media-source-mutations --suite go2 --repository "$PWD" --output "$output" \
  > "$output/mutations.json"
if run_owned 180 "$output/old-cdr.log" \
  go test -race -overlay "$output/old-cdr.json" ./go/internal/agent/ros2camera \
  -run '^Test(Go2ResolutionH264DecodesGeneratedPixels|RecordedGo2ReplayDecodesInterFrames)$' \
  -v -count=1; then
  cat "$output/old-cdr.log"; echo 'Old CDR decoder unexpectedly passed' >&2; exit 1
fi
grep -q 'Go2 resolution H264 decode failed:' "$output/old-cdr.log"
grep -q '^--- FAIL: TestGo2ResolutionH264DecodesGeneratedPixels ' "$output/old-cdr.log"
grep -q '^--- FAIL: TestRecordedGo2ReplayDecodesInterFrames ' "$output/old-cdr.log"
grep -q 'recorded CDR replay changed access unit:' "$output/old-cdr.log"
for variant in wrong-format empty-camera-label; do
  CGO_ENABLED=0 go test -tags regression_go2_h264 -overlay "$output/$variant.json" -c ./go/internal/agent/containerd -o "$output/$variant.test"
done
host_pid_namespace=$(readlink /proc/self/ns/pid)
run_kernel() {
  local label result=0
  local label_uuid
  label_uuid=$(</proc/sys/kernel/random/uuid)
  label="ci-go2-${label_uuid//-/}"
  label="${label:0:19}"
  [[ ! -e /dev/video128 && ! -L /dev/video128 ]] || return 2
  "$swift_cli" go2-owned-command --timeout 90 \
    --log "$output/kernel-${label#ci-go2-}.log" -- \
    sudo -n env PATH="$PATH" GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted WENDY_GO2_CAMERA_LABEL="$label" \
    unshare --mount --pid --fork --kill-child=KILL --mount-proc \
    bash .github/scripts/test-go2-h264-loopback.sh --inside "$1" "$output/capture.test" "$host_pid_namespace" || result=$?
  cat "$output/kernel-${label#ci-go2-}.log" || return 125
  # A normal waited namespace exit drained its PID1 and children. On a signal
  # or watchdog, keep the owned node for disposable-runner teardown instead of
  # racing uncertain pending users of its device descriptor.
  if (( result >= 124 )); then echo 'Go2 namespace drain uncertain; refusing node cleanup.' >&2; return "$result"; fi
  sudo env GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted \
    "$swift_cli" go2-camera-cleanup --label "$label" || return 125
  return "$result"
}
run_kernel "$output/normal.test" 2>&1 | tee "$output/normal.log"
grep -q '^--- PASS: TestGo2H264KernelServiceAndContainerDelivery ' "$output/normal.log"
grep -q 'GO2_KERNEL_CONTAINER_DECODE_VERIFIED' "$output/normal.log"
for variant in wrong-format empty-camera-label; do
  if run_kernel "$output/$variant.test" > "$output/$variant.log" 2>&1; then
    cat "$output/$variant.log"; echo "Go2 mutation unexpectedly passed: $variant" >&2; exit 1
  fi
  cat "$output/$variant.log"
  grep -q '^--- FAIL: TestGo2H264KernelServiceAndContainerDelivery ' "$output/$variant.log"
  if [[ $variant == wrong-format ]]; then
    grep -q 'Go2 writer kernel format is not H264 640x360' "$output/$variant.log"
  else
    grep -q 'Go2 camera entitlement did not retain active consumer' "$output/$variant.log"
  fi
  [[ ! -e /dev/video128 && ! -L /dev/video128 ]]
done
if grep -q '^--- SKIP:' "$output/"*.log; then echo 'Go2 required test skipped' >&2; exit 1; fi
