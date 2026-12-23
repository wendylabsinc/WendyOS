#!/bin/bash
set -uo pipefail

# Smoke test for WendyOS devices (Jetson and Pi).
# Clones WendySamples, runs appropriate tests based on device type, cleans up.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/test-harness.sh"

# ── Usage ───────────────────────────────────────────────────────────

usage() {
    cat <<EOF
Usage: $(basename "$0") [OPTIONS]

Smoke test for WendyOS devices (Jetson and Pi). Clones WendySamples, runs
foundational examples across all languages, and optionally tests GPU samples
on Jetson devices.

Options:
  -h, --hostname HOST         Device hostname (skips auto-discovery)
  -w, --wendy PATH            Path to wendy binary (default: wendy on PATH)
  --device-type jetson|pi     Device type (auto-detected if omitted)
  --skip-gpu                  Force skip GPU samples even on Jetson
  --samples-dir PATH          Run all wendy apps found in PATH (recursive)
  --samples-branch BRANCH     Git branch (default: main)
  --persistent-app APP_ID     Check startup for this app in --samples-dir (repeatable)
  --help                      Show this help message

Examples:
  $(basename "$0")                                        # auto-discover everything
  $(basename "$0") -h wendyos-merry-aurora                # explicit host
  $(basename "$0") -h jetson-01 --device-type jetson      # explicit Jetson
  $(basename "$0") --samples-dir ../WendySamples          # run all apps in dir
EOF
    exit 0
}

# ── Parse arguments ─────────────────────────────────────────────────

HOSTNAME=""
HOSTNAME_PROVIDED=false
WENDY="wendy"
DEVICE_TYPE=""
SKIP_GPU=false
SAMPLES_DIR=""
SAMPLES_DIR_PROVIDED=false
SAMPLES_BRANCH="main"
PERSISTENT_APPS=()

while [[ $# -gt 0 ]]; do
    case "$1" in
        -h|--hostname)      HOSTNAME="$2"; HOSTNAME_PROVIDED=true; shift 2 ;;
        -w|--wendy)         WENDY="$2"; shift 2 ;;
        --device-type)      DEVICE_TYPE="$2"; shift 2 ;;
        --skip-gpu)         SKIP_GPU=true; shift ;;
        --samples-dir)      SAMPLES_DIR="$2"; SAMPLES_DIR_PROVIDED=true; shift 2 ;;
        --samples-branch)   SAMPLES_BRANCH="$2"; shift 2 ;;
        --persistent-app)   PERSISTENT_APPS+=("$2"); shift 2 ;;
        --help)             usage ;;
        *)                  echo "Unknown option: $1"; usage ;;
    esac
done

# Add .local suffix only for bare mDNS hostnames (no dots or colons).
# Leave IPs, FQDNs, and IPv6 addresses unchanged.
if [[ "$HOSTNAME_PROVIDED" == true ]] && [[ "$HOSTNAME" != *.local ]] && [[ "$HOSTNAME" != *.* ]] && [[ "$HOSTNAME" != *:* ]]; then
    HOSTNAME="${HOSTNAME}.local"
fi

# ── Phase 1: Setup ──────────────────────────────────────────────────

echo -e "${BOLD}==> Phase 1: Setup${RESET}"

validate_wendy_binary || exit 1
echo -e "${BOLD}==> Using wendy: ${WENDY}${RESET}"

if require_tool timeout; then
    APP_TIMEOUT_CMD=timeout
elif require_tool gtimeout; then
    APP_TIMEOUT_CMD=gtimeout
else
    echo -e "${RED}ERROR: timeout or gtimeout is required${RESET}"
    exit 1
fi
echo ""

# ── Phase 2: Clone WendySamples ─────────────────────────────────────

echo -e "${BOLD}==> Phase 2: Acquire samples${RESET}"

CLONE_DIR=""
if [[ -n "$SAMPLES_DIR" ]]; then
    if [[ ! -d "$SAMPLES_DIR" ]]; then
        echo -e "${RED}ERROR: Samples directory not found: $SAMPLES_DIR${RESET}"
        exit 1
    fi
    SAMPLES_DIR="$(cd "$SAMPLES_DIR" && pwd)"
    echo "Using local samples: $SAMPLES_DIR"
else
    CLONE_DIR=$(mktemp -d)
    trap 'rm -rf "$CLONE_DIR"' EXIT
    echo "Cloning WendySamples ($SAMPLES_BRANCH) into $CLONE_DIR..."
    git clone --depth 1 --branch "$SAMPLES_BRANCH" \
        https://github.com/wendylabsinc/samples.git "$CLONE_DIR" 2>&1 | tail -1
    SAMPLES_DIR="$CLONE_DIR"
fi
echo ""

# ── Phase 3: Discover device ────────────────────────────────────────

echo -e "${BOLD}==> Phase 3: Device discovery${RESET}"

if [[ -z "$HOSTNAME" ]]; then
    discover_device "$WENDY" || exit 1
fi

echo -e "${BOLD}==> Target device: ${HOSTNAME}${RESET}"
echo ""

# ── Phase 4: Auto-detect device type ────────────────────────────────

echo -e "${BOLD}==> Phase 4: Device type detection${RESET}"

if [[ -z "$DEVICE_TYPE" ]]; then
    echo "Auto-detecting device type..."
    HW_JSON=$("$WENDY" hardware list --json --device "$HOSTNAME" 2>&1) || true
    if echo "$HW_JSON" | grep -qiE "nvidia|jetson"; then
        DEVICE_TYPE="jetson"
    else
        DEVICE_TYPE="pi"
    fi
fi

echo -e "Device type: ${BOLD}${DEVICE_TYPE}${RESET}"
if [[ "$DEVICE_TYPE" == "jetson" ]] && [[ "$SKIP_GPU" == true ]]; then
    echo "(GPU samples will be skipped per --skip-gpu)"
fi
echo ""

# ── Phase 5: Run samples ───────────────────────────────────────────

TESTED_APPS=()

is_persistent_app() {
    local id
    for id in ${PERSISTENT_APPS[@]+"${PERSISTENT_APPS[@]}"}; do
        [[ "$id" == "$1" ]] && return 0
    done
    return 1
}

check_app_running() {
    local app_id="$1" expected_services state sample
    expected_services=$(jq -c '(.services // {}) | keys' wendy.json) || return 1

    # A group can report RUNNING while one member is stopped. Check every
    # declared service across the same 10-second window as wendy run --wait-ready.
    for sample in 1 2 3; do
        state=$("$APP_TIMEOUT_CMD" -k 1s 5s "$WENDY" apps list --json --device "$HOSTNAME" |
            jq -c --arg app "$app_id" '.[] | select(.name == $app)') || {
            echo "Could not read running state for $app_id." >&2
            return 1
        }
        if ! jq -e -s --argjson expected "$expected_services" '
                length == 1 and (.[0] |
                    .runningState == "RUNNING" and (.failureCount // 0) == 0 and
                    ($expected - [.services[]? | select(.runningState == "RUNNING") | .name] == []))
            ' <<< "$state" >/dev/null; then
            echo "$app_id did not stay running with all expected services ($expected_services): ${state:-app missing}." >&2
            return 1
        fi
        if [[ "$sample" != 3 ]]; then
            sleep 5
        fi
    done
}

run_app_command() (
    local dir="$1" app_id="$2"
    shift 2
    cd "$dir" || exit
    "$APP_TIMEOUT_CMD" -k 15s 15m "$WENDY" run --device "$HOSTNAME" "$@" || exit $?
    if [[ "${1:-}" == --detach ]]; then
        check_app_running "$app_id"
    fi
)

run_app() {
    local test_name="$1"
    shift
    run_test "$test_name" run_app_command "$@" </dev/null
}

app_cleanup() {
    "$APP_TIMEOUT_CMD" -k 5s 1m "$WENDY" apps "$@" --device "$HOSTNAME" </dev/null &>/dev/null || true
}

if [[ "$SAMPLES_DIR_PROVIDED" == true ]]; then
    echo -e "${BOLD}==> Phase 5: Run all apps in ${SAMPLES_DIR}${RESET}"

    while IFS= read -r wendy_json; do
        dir="$(dirname "$wendy_json")"
        test_name="${dir#"$SAMPLES_DIR/"}"

        # Validate JSON
        if ! jq . "$wendy_json" >/dev/null 2>&1; then
            skip_test "$test_name (invalid wendy.json)"
            continue
        fi

        # Extract appId
        app_id=$(jq -r '.appId' "$wendy_json" 2>/dev/null)
        if [[ -z "$app_id" || "$app_id" == "null" ]]; then
            skip_test "$test_name (no appId)"
            continue
        fi

        # Apps expected to persist get a startup check. Other apps run to completion.
        run_flags=()
        if is_persistent_app "$app_id" ||
            jq -e '.readiness or any(.services[]?; .readiness)' "$wendy_json" >/dev/null 2>&1; then
            run_flags+=(--detach)
        fi

        # Pre-cleanup: remove leftover container and image from previous runs
        echo "  Starting $test_name"
        app_cleanup remove "$app_id" --force --cleanup

        # Run the app
        run_app "$test_name" "$dir" "$app_id" ${run_flags[@]+"${run_flags[@]}"}

        # Track tested apps for GPU dedup
        TESTED_APPS+=("$dir")

        # Post-cleanup: stop and remove container + image
        app_cleanup stop "$app_id"
        app_cleanup remove "$app_id" --force --cleanup

    done < <(find "$SAMPLES_DIR" -name wendy.json -type f 2>/dev/null | sort)
    echo ""
else
    echo -e "${BOLD}==> Phase 5: Foundational samples${RESET}"

    EXAMPLES=(hello-world simple-server web-app persistent-volume sqlite-persistence)
    LANGUAGES=(python swift rust node-typescript cpp)

    is_server() {
        [[ "$1" == "simple-server" || "$1" == "web-app" ]]
    }

    for example in "${EXAMPLES[@]}"; do
        echo -e "${BOLD}--- $example ---${RESET}"

        for lang in "${LANGUAGES[@]}"; do
            test_name="$lang/$example"
            dir="$SAMPLES_DIR/$lang/$example"

            # Check directory exists
            if [[ ! -d "$dir" ]]; then
                skip_test "$test_name (no directory)"
                continue
            fi

            # Generate wendy.json via wendy init if missing (swift/python only)
            case "$lang" in
                swift|python) ensure_wendy_json "$dir" "$lang" "wendyos" "$WENDY" ;;
            esac

            # Check wendy.json exists
            if [[ ! -f "$dir/wendy.json" ]]; then
                skip_test "$test_name (no wendy.json)"
                continue
            fi

            # Extract appId
            app_id=$(jq -r '.appId' "$dir/wendy.json" 2>/dev/null)
            if [[ -z "$app_id" || "$app_id" == "null" ]]; then
                skip_test "$test_name (no appId)"
                continue
            fi

            # Pre-cleanup: remove leftover container and image from previous runs
            echo "  Starting $test_name"
            app_cleanup remove "$app_id" --force --cleanup

            # Run the example
            if is_server "$example"; then
                run_app "$test_name" "$dir" "$app_id" --detach
            else
                run_app "$test_name" "$dir" "$app_id"
            fi

            # Track tested apps for GPU dedup
            TESTED_APPS+=("$dir")

            # Post-cleanup: stop and remove container + image
            app_cleanup stop "$app_id"
            app_cleanup remove "$app_id" --force --cleanup

            # Clean up generated wendy.json
            cleanup_generated_wendy_json "$dir"
        done

        echo ""
    done
fi

# ── Phase 6: GPU samples (Jetson only) ─────────────────────────────

echo -e "${BOLD}==> Phase 6: GPU samples${RESET}"

if [[ "$DEVICE_TYPE" != "jetson" ]]; then
    echo "Skipping GPU samples (device type: $DEVICE_TYPE)"
    echo ""
elif [[ "$SKIP_GPU" == true ]]; then
    echo "Skipping GPU samples (--skip-gpu)"
    echo ""
else
    GPU_FOUND=0

    while IFS= read -r wendy_json; do
        # Check for GPU entitlement
        if ! has_gpu_entitlement "$wendy_json"; then
            continue
        fi

        gpu_dir="$(dirname "$wendy_json")"

        # Skip if already tested in Phase 5
        already_tested=false
        for tested in "${TESTED_APPS[@]}"; do
            if [[ "$gpu_dir" == "$tested" ]]; then
                already_tested=true
                break
            fi
        done
        if [[ "$already_tested" == true ]]; then
            continue
        fi

        # Extract test name relative to samples dir
        test_name="${gpu_dir#"$SAMPLES_DIR/"}"

        # Extract appId
        app_id=$(jq -r '.appId' "$wendy_json" 2>/dev/null)
        if [[ -z "$app_id" || "$app_id" == "null" ]]; then
            skip_test "$test_name (no appId)"
            continue
        fi

        ((GPU_FOUND++))

        # Pre-cleanup: remove leftover container and image from previous runs
        echo "  Starting $test_name"
        app_cleanup remove "$app_id" --force --cleanup

        # All GPU samples run detached (they're long-running)
        run_app "$test_name" "$gpu_dir" "$app_id" --detach

        # Post-cleanup: stop and remove container + image
        app_cleanup stop "$app_id"
        app_cleanup remove "$app_id" --force --cleanup

    done < <(find "$SAMPLES_DIR" -name wendy.json -type f 2>/dev/null)

    if [[ $GPU_FOUND -eq 0 ]]; then
        echo "No GPU samples found in samples repo."
    fi
    echo ""
fi

# ── Phase 7: Summary ───────────────────────────────────────────────

print_summary
exit $?
