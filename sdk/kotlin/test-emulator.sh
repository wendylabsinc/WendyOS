#!/bin/bash
# Run the debug consumer produced by check.sh in a disposable emulator instance.
set -euo pipefail
apk=${1:?Pass the fixture APK}
avd=${2:?Pass a dedicated test AVD name}
sdk=${ANDROID_HOME:?Set ANDROID_HOME}
port=${VIEWER_PORT:-5584}
serial=emulator-$port
adb="$sdk/platform-tools/adb"
device() { "$adb" -s "$serial" "$@"; }
if ! "$sdk/emulator/emulator" -list-avds | grep -Fx "$avd" >/dev/null; then
    echo "Missing test AVD: $avd. Check ANDROID_AVD_HOME before building." >&2
    exit 1
fi
if "$adb" devices | awk '{print $1}' | grep -Fx "$serial"; then
    echo "Emulator port already occupied. Set VIEWER_PORT to a free even port." >&2
    exit 1
fi
"$sdk/emulator/emulator" -avd "$avd" -port "$port" -read-only -no-snapshot \
    -no-window -no-audio -no-boot-anim -gpu swiftshader -no-metrics &
pid=$!
trap 'kill "$pid" 2>/dev/null || true; wait "$pid" || true' EXIT
deadline=$((SECONDS+240))
until [[ $(device shell getprop sys.boot_completed 2>/dev/null | tr -d '\r') == 1 ]]; do
    if ! kill -0 "$pid" || (( SECONDS >= deadline )); then
        echo "Emulator did not boot" >&2
        exit 1
    fi
    sleep 2
done
device emu avd name | tr -d '\r' | grep -Fx "$avd"
device shell wm dismiss-keyguard
if [[ -n "${3:-}" ]]; then
    # The Gradle library test APK contains its own host. Check the runner's
    # result because adb can return success after a failed instrumentation run.
    device install -r -t "$3"
    result=$(device shell am instrument -w dev.wendy.kit.test/androidx.test.runner.AndroidJUnitRunner)
    echo "$result"
    tr -d '\r' <<<"$result" | grep -E '^OK \([1-9][0-9]* tests?\)$' >/dev/null
fi
device install -r "$apk"
device logcat -c
device shell am start -W -n example.orchard/.Viewer
deadline=$((SECONDS+60))
while (( SECONDS < deadline )); do
    log=$(device logcat -d -v brief -s Orchard AndroidRuntime:E)
    if grep -Eq 'E/Orchard|FATAL EXCEPTION' <<<"$log"; then break; fi
    if grep -Fq 'PASS shared app and camera connection' <<<"$log" &&
        grep -Fq 'PASS locked browser start for both policies' <<<"$log" &&
        grep -Fq 'PASS browser rotation' <<<"$log" &&
        grep -Fq 'PASS account lifecycle, display' <<<"$log"; then
        echo "$log"
        exit 0
    fi
    sleep 1
done
echo "Orchard lifecycle contract failed" >&2
device logcat -d -s Orchard AndroidRuntime:E
exit 1
