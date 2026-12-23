#!/bin/bash
# Stage every Apple product together so each app links one native runtime.
set -euo pipefail
exec bash "$(dirname "$0")/Companion/build.sh" "${1:-${SDK_OUTPUT:?Pass a new package directory}}"
