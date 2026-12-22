import AuthenticationServices
import SwiftUI
import UniformTypeIdentifiers
import WendyCamera

@main
struct OrchardViewer: App {
    var body: some Scene {
        WindowGroup { Viewer() }
    }
}

struct Viewer: View {
    @Environment(\.webAuthenticationSession) private var browser

    // Register the HTTPS callback with the provider and add its associated
    // domain to this app. Only load trusted deployment settings from the bundle.
    private struct Deployment: Decodable {
        let settings: Account.Settings
        let redirect: URL
    }

    private static let deployment: Deployment? = {
        guard let url = Bundle.main.url(forResource: "Deployment", withExtension: "json"),
              let data = try? Data(contentsOf: url) else { return nil }
        return try? JSONDecoder().decode(Deployment.self, from: data)
    }()

    @State private var account: Account?
    @State private var assets: [Asset]?
    @State private var tenant = ""
    @State private var assetID = ""
    @State private var importing = false
    @State private var device: Device?
    @State private var cameras: [Camera] = []
    @State private var selected = ""
    @State private var message = ""
    @State private var operation: Task<Void, Never>?

    var body: some View {
        VStack(spacing: 16) {
            if let device {
                Picker("Camera", selection: $selected) {
                    ForEach(cameras) { Text($0.name).tag($0.id) }
                }
                CameraView(device: device, cameraID: selected) { error in
                    if error == .signIn { report(error) }
                }
                Button("Disconnect") { disconnect() }
            } else if let account, let assets {
                if assets.isEmpty {
                    Text("No devices available.")
                } else {
                    Picker("Device", selection: $assetID) {
                        ForEach(assets) { Text($0.name.isEmpty ? $0.id : $0.name).tag($0.id) }
                    }
                    Button("Connect") {
                        let id = assetID
                        run { try await show(account.connect(asset: id)) }
                    }
                    .disabled(operation != nil || assetID.isEmpty)
                }
                Button("Refresh devices") { run { try await refresh(account) } }
                    .disabled(operation != nil)
                Button("Sign out") {
                    run {
                        defer { clearAccount() }
                        try await account.signOut()
                    }
                }
                .disabled(operation != nil)
            } else {
                if let deployment = Self.deployment {
                    Button("Sign in with browser") {
                        run { try await signIn(deployment) }
                    }
                    .disabled(operation != nil)
                }
                TextField("Tenant ID for exported login", text: $tenant)
                TextField("Asset ID", text: $assetID)
                Button("Open exported login") { importing = true }
                    .disabled(operation != nil || tenant.isEmpty || assetID.isEmpty)
                    .fileImporter(isPresented: $importing, allowedContentTypes: [.json]) { result in
                        guard case .success(let url) = result else { return }
                        run {
                            let scoped = url.startAccessingSecurityScopedResource()
                            defer { if scoped { url.stopAccessingSecurityScopedResource() } }
                            try await show(Device.connect(
                                tenant: tenant, asset: assetID, login: Data(contentsOf: url)))
                        }
                    }
            }
            if operation != nil {
                ProgressView()
                Button("Cancel") { operation?.cancel() }
            }
            if !message.isEmpty { Text(message) }
        }
        .padding()
        .onAppear {
            if let deployment = Self.deployment {
                run { try await signIn(deployment, restore: true) }
            }
        }
        .onDisappear {
            operation?.cancel()
            disconnect()
            clearAccount()
        }
    }

    private func run(_ action: @escaping @MainActor () async throws -> Void) {
        guard operation == nil else { return }
        message = ""
        operation = Task {
            defer { operation = nil }
            do { try await action() }
            catch is CancellationError {}
            catch { report(error) }
        }
    }

    private func signIn(_ deployment: Deployment, restore: Bool = false) async throws {
        let store = try KeychainStore(settings: deployment.settings, slot: "primary")
        let session = try await Account(settings: deployment.settings, store: store)
        let profile: Account.Profile
        if restore {
            do { profile = try await session.restore() }
            catch CameraError.signIn { return }
        } else {
            profile = try await session.signIn(redirect: deployment.redirect, using: browser)
        }
        try Task.checkCancellation()
        account = session
        assets = []
        message = profile.profileWarning ?? ""
        try await refresh(session)
    }

    private func refresh(_ account: Account) async throws {
        let list = try await account.assets()
        try Task.checkCancellation()
        assets = list
        if !list.contains(where: { $0.id == assetID }) { assetID = list.first?.id ?? "" }
    }

    private func show(_ client: Device) async throws {
        let list = try await client.cameras()
        try Task.checkCancellation()
        guard let first = list.first else {
            message = "No compatible cameras."
            return
        }
        cameras = list
        selected = first.id
        device = client
    }

    private func disconnect() {
        device?.close()
        device = nil
        cameras = []
        selected = ""
        message = ""
    }

    private func clearAccount() {
        account?.close()
        account = nil
        assets = nil
        assetID = ""
    }

    private func report(_ error: Error) {
        guard !Task.isCancelled else { return }
        disconnect()
        if let cameraError = error as? CameraError {
            if cameraError == .signIn { clearAccount() }
            message = cameraError.localizedDescription
        } else {
            message = "Could not complete the request."
        }
    }
}
