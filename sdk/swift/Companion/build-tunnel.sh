#!/bin/bash
# Build the packet tunnel as a separate static product. Its Go runtime must
# only be linked into the extension process, never into the containing app.
set -euo pipefail
# shellcheck source=sdk/swift/Companion/framework.sh
source "$(dirname "$0")/framework.sh"
: "${1:?usage: build-tunnel.sh OUTPUT_DIRECTORY}"
mkdir -p "$1"
output="$(cd "$1" && pwd)/WendyTunnel.xcframework"
if [[ -e "$output" ]]; then
    echo "$output already exists" >&2
    exit 1
fi
cd "$(dirname "$0")/../../../apps/apple"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
sources="../../sdk/swift/Companion/Sources"
cat > "$work/Provider.swift" <<'SWIFT'
import WendyTunnel
final class PacketTunnelProvider: WendyPacketTunnelProvider, @unchecked Sendable {}
SWIFT
args=()
for sdk in iphoneos iphonesimulator; do
    target=arm64-apple-ios18.0
    if [[ "$sdk" == iphonesimulator ]]; then
        target+=-simulator
    fi
    SRCROOT="$PWD" PLATFORM_NAME="$sdk" WENDY_VPN_BUILD_DIR="$work" \
        GOFLAGS="${GOFLAGS:-} -trimpath -ldflags=-w" bash Scripts/build-ios-vpn.sh
    # Only the public textual interface travels to clients. The implementation
    # uses a private C module for the bridge to the embedded Go archive.
    xcrun --sdk "$sdk" swiftc -swift-version 6 -target "$target" -application-extension \
        -O -whole-module-optimization -parse-as-library -enable-library-evolution \
        -I "$sources/Tunnel" -D WENDY_TUNNEL_SDK -module-name WendyTunnel \
        -emit-module-path "$work/$sdk/WendyTunnel.swiftmodule" \
        -emit-module-interface-path "$work/$sdk/WendyTunnel.swiftinterface" \
        -emit-object -o "$work/$sdk/WendyTunnel.o" \
        "$sources/Shared/VPNConfiguration.swift" "$sources/Tunnel/WendyPacketTunnelProvider.swift"
    framework "$work/$sdk" "$sdk" WendyTunnel "$work/$sdk/libwendyvpn.a"
    # A separate Swift module must be able to link the provider using only
    # the framework, without seeing the private module map or Go inputs.
    xcrun --sdk "$sdk" swiftc -swift-version 6 -target "$target" -application-extension \
        -F "$work/$sdk" -framework WendyTunnel -emit-library -o "$work/$sdk/Provider.dylib" "$work/Provider.swift"
    args+=(-framework "$work/$sdk/WendyTunnel.framework")
done
xcodebuild -create-xcframework "${args[@]}" -output "$output"
