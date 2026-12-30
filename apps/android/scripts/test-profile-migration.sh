#!/usr/bin/env bash
# Use separate instrumentation processes so the native host starts from disk each time.
set -euo pipefail
serial=${1:?Pass a dedicated emulator serial with debug and test APKs installed}
app=${2:-dev.wendy.android}
[[ $serial =~ ^emulator-[0-9]+$ && $app =~ ^[a-zA-Z0-9_.]+$ ]] || exit 2
run=$(python3 -c 'import uuid; print(uuid.uuid4())')
for phase in legacy restart corrupt; do
    echo "Checking profile migration ($phase)"
    result=$(adb -s "$serial" shell am instrument -w \
        -e class dev.wendy.android.ProfileMigrationTest \
        -e wendyProfileRun "$run" -e wendyProfilePhase "$phase" \
        "$app.test/androidx.test.runner.AndroidJUnitRunner")
    printf '%s\n' "$result"
    tr -d '\r' <<<"$result" | grep -Fx 'OK (1 test)' >/dev/null
done
