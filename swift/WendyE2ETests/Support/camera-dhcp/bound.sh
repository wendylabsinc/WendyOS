#!/bin/sh
# udhcpc passes its event as the first argument of an executable callback.
exec "${WENDY_E2E_CAMERA_DHCP_TOOL:?}" camera-dhcp-fixture binding "$1"
