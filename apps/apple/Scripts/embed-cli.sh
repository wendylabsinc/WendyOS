#!/bin/bash
set -euo pipefail
BIN="$TARGET_BUILD_DIR/$EXECUTABLE_FOLDER_PATH"
FRAMEWORKS="$TARGET_BUILD_DIR/$FRAMEWORKS_FOLDER_PATH"
mkdir -p "$BIN" "$FRAMEWORKS"
# Replace signed files atomically so a running copy keeps its original inode.
sign_file() {
  if [[ "${CODE_SIGNING_ALLOWED:-NO}" == YES && -n "${EXPANDED_CODE_SIGN_IDENTITY:-}" ]]; then
    codesign --force --options runtime --timestamp=none --sign "$EXPANDED_CODE_SIGN_IDENTITY" "$1"
  else
    codesign --force --sign - "$1"
  fi
}
USB="$(mktemp "$FRAMEWORKS/.libusb.XXXXXX")"
trap 'rm -f "$USB"' EXIT
install -m 755 "$SRCROOT/Build/libusb-1.0.dylib" "$USB"
sign_file "$USB"
mv -f "$USB" "$FRAMEWORKS/libusb-1.0.dylib"
# Distinguish intentional standalone builds from a broken installer bundle.
RESOURCES="$TARGET_BUILD_DIR/$UNLOCALIZED_RESOURCES_FOLDER_PATH"
mkdir -p "$RESOURCES"
if [[ "${WENDY_BUNDLE_CLI:-YES}" == NO ]]; then
  touch "$RESOURCES/WendyCLI.disabled"
  rm -f "$BIN/wendy"
  exit 0
fi
rm -f "$RESOURCES/WendyCLI.disabled"
CLI="$(mktemp "$BIN/.wendy.XXXXXX")"
trap 'rm -f "$CLI"' EXIT
install -m 755 "$SRCROOT/Build/wendy" "$CLI"
USB_DEPENDENCY="$(otool -L "$CLI" | awk '/libusb.*dylib/{print $1; exit}')"
if [[ -n "$USB_DEPENDENCY" ]]; then
  install_name_tool -change "$USB_DEPENDENCY" '@executable_path/../Frameworks/libusb-1.0.dylib' "$CLI"
fi
sign_file "$CLI"
mv -f "$CLI" "$BIN/wendy"
