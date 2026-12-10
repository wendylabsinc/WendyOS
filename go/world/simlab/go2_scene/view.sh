#!/bin/sh
# Start the native viewer using the current Python environment.
set -eu

script=$(dirname "$0")/live_scene.py
if [ "$(uname -s)" = Darwin ]; then
    export MUJOCO_GL="${MUJOCO_GL:-cgl}"
    for arg do
        if [ "$arg" = "--check" ]; then
            exec python3 "$script" "$@"
        fi
    done
    # mjpython owns the macOS UI thread. Standalone CPython builds locate
    # libpython relative to the interpreter, outside the launcher's app bundle.
    libdir=$(python3 -c 'import sysconfig; print(sysconfig.get_config_var("LIBDIR") or "")')
    if [ -d "$libdir" ]; then
        export DYLD_FALLBACK_LIBRARY_PATH="$libdir:${DYLD_FALLBACK_LIBRARY_PATH:-/usr/local/lib:/usr/lib}"
    fi
    exec mjpython "$script" -ApplePersistenceIgnoreState YES "$@"
fi
exec python3 "$script" "$@"
