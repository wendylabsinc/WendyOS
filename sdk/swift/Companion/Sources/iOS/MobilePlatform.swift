import SwiftUI
import UIKit
import SafariServices
#if targetEnvironment(simulator) && DEBUG
import UniformTypeIdentifiers
#endif

/// Presents a web page in a system Safari sheet.
public struct BrowserSheet: UIViewControllerRepresentable {
    public init(url: URL) { self.url = url }

    let url: URL
    public func makeUIViewController(context: Context) -> SFSafariViewController { SFSafariViewController(url: url) }
    public func updateUIViewController(_ controller: SFSafariViewController, context: Context) {}
}

#if targetEnvironment(simulator) && DEBUG
struct SimulatorSignInLink: View {
    let url: URL
    @State private var copied = false

    var body: some View {
        VStack(spacing: 5) {
            Button(copied ? "Copy sign-in link again" : "Copy sign-in link for Mac") {
                UIPasteboard.general.setItems([[UTType.url.identifier: url, UTType.utf8PlainText.identifier: url.absoluteString]],
                                              options: [.localOnly: true, .expirationDate: Date().addingTimeInterval(300)])
                copied = true
            }
            Text(copied ? "Paste in Safari on your Mac. Keep Wendy open." : "Use your Mac or iPhone passkey in Safari on your Mac.")
                .font(.caption).foregroundStyle(.secondary)
        }
        .frame(maxWidth: .infinity).padding(10).background(.bar)
    }
}
#endif

// Compact sheets stack their panes; iPad retains side-by-side content.
struct HSplitView<Content: View>: View {
    @Environment(\.horizontalSizeClass) private var sizeClass
    @ViewBuilder let content: Content
    var body: some View {
        if sizeClass == .compact { ScrollView { VStack(alignment: .leading, spacing: 16) { content } } }
        else { HStack(alignment: .top, spacing: 16) { content } }
    }
}

enum MobileDestination: Hashable { case inventory(MobileInventorySource), device(DiscoveredDevice), lens(MobileLens), activity }

enum MobileInventorySource: CaseIterable, Hashable {
    case local, cloud

    var title: String { self == .local ? "Local devices" : "Cloud devices" }
    var tileLabel: String { self == .local ? "Local · nearby" : "Cloud" }
    var symbol: String { self == .local ? "antenna.radiowaves.left.and.right" : "globe" }
}

private struct MobileFloatingChatBottomInsetKey: EnvironmentKey {
    static let defaultValue: CGFloat = 0
}

extension EnvironmentValues {
    var mobileFloatingChatBottomInset: CGFloat {
        get { self[MobileFloatingChatBottomInsetKey.self] }
        set { self[MobileFloatingChatBottomInsetKey.self] = newValue }
    }
}

struct MobileFloatingChatScrollMargins: ViewModifier {
    @Environment(\.mobileFloatingChatBottomInset) private var inset
    func body(content: Content) -> some View {
        content.contentMargins(.bottom, inset, for: .scrollContent)
    }
}

enum MobileLensStyle {
    static let background = Color(uiColor: .systemGroupedBackground)
    static let card = Color(uiColor: .secondarySystemGroupedBackground)
    static let green = Color(red: 42/255, green: 112/255, blue: 80/255)
    static let accent = Color(uiColor: UIColor { $0.userInterfaceStyle == .dark ? UIColor(red: 159/255, green: 226/255, blue: 191/255, alpha: 1) : UIColor(red: 42/255, green: 112/255, blue: 80/255, alpha: 1) })
}

extension SavedAccount {
    public var mobileAccountLabel: String {
        guard !account.email.isEmpty else { return id }
        let scope = organizationName.isEmpty ? id : organizationName
        return scope.isEmpty || scope == account.email ? account.email : "\(account.email) · \(scope)"
    }
}

// Inventory entries are not proof of a live Cloud connection.
enum MobileInventoryPresence: Equatable {
    case connected, nearby, online, unknown, offline
    var rank: Int { switch self { case .connected, .nearby, .online: 0; case .unknown: 1; case .offline: 2 } }
    var muted: Bool { self == .unknown || self == .offline }
    static func cloud(online: Bool?, verified: Bool, fetchedAt: Date?, now: Date) -> Self {
        guard verified, let fetchedAt, now.timeIntervalSince(fetchedAt) >= 0,
              now.timeIntervalSince(fetchedAt) < 60, let online else { return .unknown }
        return online ? .online : .offline
    }
}

/// A fresh model with injectable UI state for SwiftUI previews and tests.
///
/// Supply ``model`` to the views under test and change the properties on this
/// fixture to simulate transitions. Device connection and inventory handlers
/// are stubbed. Other services still use the shared host, so omit the live
/// scene’s startup, event and mesh tasks when rendering a preview.
@MainActor
public final class AppModelPreview {
    public let model: AppModel

    public init(connectDevice: @escaping (DiscoveredDevice, UInt64, Bool) async throws -> DeviceConnection = { _, _, _ in
        throw CancellationError()
    }) {
        model = AppModel(loadDeviceApps: { [] }, loadDeviceCameras: { [] },
                         connectDevice: connectDevice, stopDeviceApp: { _, _ in })
    }

    public var initialized: Bool {
        get { model.initialized }
        set { model.initialized = newValue }
    }

    public var mobileCloudAccounts: [SavedAccount] {
        get { model.mobileCloudAccounts }
        set { model.mobileCloudAccounts = newValue }
    }

    public var mobileCloudAccount: String {
        get { model.mobileCloudAccount }
        set { model.mobileCloudAccount = newValue }
    }

    public var mobileCloudOrganizations: [CloudOrganization] {
        get { model.mobileCloudOrganizations }
        set { model.mobileCloudOrganizations = newValue }
    }

    public var mobileCloudSelectionLoading: Bool {
        get { model.mobileCloudSelectionLoading }
        set { model.mobileCloudSelectionLoading = newValue }
    }

    public var mobileCloudSelectionError: String? {
        get { model.mobileCloudSelectionError }
        set { model.mobileCloudSelectionError = newValue }
    }

    public var connected: DiscoveredDevice? {
        get { model.connected }
        set { model.connected = newValue }
    }

    public var detailError: WendyError? {
        get { model.detailError }
        set { model.detailError = newValue }
    }

    public var cameraFeeds: [CameraFeed] {
        get { model.cameraFeeds }
        set { model.cameraFeeds = newValue }
    }

    public var camerasError: String? {
        get { model.camerasError }
        set { model.camerasError = newValue }
    }
}
