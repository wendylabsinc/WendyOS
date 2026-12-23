#!/bin/bash
# Compile and link a SwiftUI client using only the distributed frameworks.
set -euo pipefail
: "${1:?usage: check.sh OUTPUT_DIRECTORY}"
package=$(cd "$1" && pwd -P)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"

cat > Client.swift <<'SWIFT'
import Combine
import SwiftUI
import WendyCamera
import WendyCompanion
import WendyHost
import WendyPlayback

@main
struct CompanionProbe: App {
    private let preview = AppModelPreview()
    private let player = VideoDecoder()
    private let cameraSession = CameraSession()
    @StateObject private var appearances = DeviceAppearanceStore()

    init() {
        let account = CloudAccount.signedIn(context: "sample", cloud: "https://cloud.example", email: "test@example.com")
        preview.mobileCloudAccounts = [SavedAccount(account: account, active: true)]
        preview.mobileCloudAccount = account.context
        preview.mobileCloudOrganizations = [CloudOrganization(id: "org", name: "Sample")]
        preview.model.mobileCloudOrganization = "org"
        _ = Publishers.CombineLatest3(preview.model.$initialized,
                                       preview.model.$mobileCloudAccount,
                                       preview.model.$mobileCloudOrganization)
    }

    func prepareWithoutViews() async throws {
        try await HostSession.shared.initializeMobile()
    }

    var body: some Scene {
        WindowGroup {
            NavigationStack {
                List {
                    NavigationLink("Set up") { NearbySetupView { } }
                    NavigationLink("VPN") { MobileVPNView(model: preview.model) }
                    NavigationLink("Manage") { CloudManagementView() }
                    if let device = preview.model.selection {
                        DeviceConnectionView(model: preview.model, device: device)
                        DeviceWiFiSettingsSheet(device: device)
                    }
                    CameraSurface(player: player)
                }
            }
            .modifier(NearbySetupPrompt())
            .environmentObject(preview.model)
            .environmentObject(appearances)
        }
    }
}
SWIFT

for sdk in iphoneos iphonesimulator; do
    target=arm64-apple-ios18.0
    slice=ios-arm64
    if [[ "$sdk" == iphonesimulator ]]; then
        target+=-simulator
        slice+=-simulator
    fi
    flags=()
    for name in WendyCamera WendyCompanion WendyHost WendyPlayback; do
        path="$package/$name.xcframework/$slice"
        if [[ ! -f "$path/$name.framework/$name" ]]; then
            echo "Missing $name framework for $sdk in $path" >&2
            exit 1
        fi
        arch=arm64-apple-ios
        if [[ "$sdk" == iphonesimulator ]]; then arch+=-simulator; fi
        test -s "$path/$name.framework/Modules/$name.swiftmodule/$arch.swiftdoc"
        flags+=(-F "$path" -framework "$name")
    done
    xcrun --sdk "$sdk" swiftc -target "$target" -swift-version 6 -parse-as-library \
        -module-cache-path "$work/modules" "${flags[@]}" Client.swift -o "Client-$sdk"
    echo "Linked companion client for $sdk"
done
