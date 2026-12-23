#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
case "${VIEWER_TAGS:-}" in
    '') variant=assembleRelease ;;
    viewerfixture) variant=assembleDebug ;;
    *) echo "Only viewerfixture may be selected for contract testing" >&2; exit 2 ;;
esac
./gradlew --max-workers=3 "$variant" "$@"
