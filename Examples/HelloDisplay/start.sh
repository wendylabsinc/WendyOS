#!/usr/bin/env bash
set -eu

export XDG_RUNTIME_DIR=/tmp/xdg
install -d -m 700 "$XDG_RUNTIME_DIR"

# The container has no seat daemon and no input devices.
export LIBSEAT_BACKEND=builtin SEATD_VTBOUND=0 WLR_LIBINPUT_NO_DEVICES=1

# Wait for a screen: without one, cage and Chromium keep a CPU core busy.
# The trap lets the app stop while it waits: PID 1 ignores TERM without one.
trap 'exit 0' TERM
has_screen() { grep -qx connected /sys/class/drm/*/status 2>/dev/null; }
has_screen || echo "HelloDisplay: no screen is connected"
until has_screen; do sleep 1; done

# As root, Chromium starts only with --no-sandbox.
# The filter keeps the page's lines, cage's errors and Chromium's fatal errors.
exec cage -- chromium --no-sandbox --no-first-run --kiosk --ozone-platform=wayland \
    --enable-logging=stderr file:///app/index.html \
    2> >(sed -un 's/.*"\(HelloDisplay: [^"]*\)".*/\1/p; /\[ERROR\]/p; /:FATAL:/p')
