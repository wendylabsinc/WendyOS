import AuthenticationServices
import SwiftUI
import UniformTypeIdentifiers
import WendyCamera

@main
struct OrchardViewer: App {
    // Reopening the window must still respect any sign-out in progress.
    @State private var session = CameraSession()

    var body: some Scene {
        #if os(macOS)
        // The deployment's primary Keychain slot must have a single writer.
        Window("Orchard Viewer", id: "viewer") { Viewer(session: session) }
        #else
        WindowGroup { Viewer(session: session) }
        #endif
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

    private enum Action: Equatable {
        case restore, signIn, signOut, refreshAssets, refreshCameras
        case connect(Asset)
        case imported(URL)
    }

    let session: CameraSession
    @State private var action: Action?
    @State private var tenant = ""
    @State private var assetID = ""
    @State private var cameraID = ""
    @State private var retryRestore = false
    @State private var importing = false
    @State private var message = ""

    var body: some View {
        let state = session.snapshot
        VStack(spacing: 16) {
            Group {
                if let connection = state.connection {
                    cameraPicker(connection)
                } else if let profile = state.profile {
                    if let warning = profile.profileWarning { Text(warning) }
                    devicePicker(state.assets)
                    Button("Sign out") { action = .signOut }
                } else if retryRestore {
                    Button("Retry restore") { action = .restore }
                } else {
                    signInOptions
                }
            }
            .disabled(action != nil)

            if let activity = state.activity {
                ProgressView(label(for: activity))
                if activity != .signingOut {
                    Button("Cancel") { session.cancel() }
                }
            }
            if !message.isEmpty { Text(message) }
        }
        .padding()
        .onAppear {
            if Self.deployment != nil { action = .restore }
        }
        .task(id: action) {
            guard let action else { return }
            await perform(action)
        }
        .onDisappear {
            action = nil
            session.close()
        }
    }

    private func label(for activity: CameraSession.Activity) -> String {
        switch activity {
        case .authenticating: action == .restore ? "Restoring session…" : "Signing in…"
        case .refreshingAssets: "Loading devices…"
        case .connecting: "Connecting…"
        case .refreshingCameras: "Loading cameras…"
        case .signingOut: "Signing out…"
        @unknown default: "Working…"
        }
    }

    @ViewBuilder private func cameraPicker(_ connection: CameraSession.Connection) -> some View {
        let cameras = connection.cameras
        if let selected = cameras.first(where: { $0.id == cameraID }) ?? cameras.first {
            Picker("Camera", selection: Binding(get: { selected.id }, set: { cameraID = $0 })) {
                ForEach(cameras) { Text($0.name).tag($0.id) }
            }
            CameraView(device: connection.device, camera: selected) { error in
                guard session.snapshot.connection?.device === connection.device, error == .signIn else { return }
                session.close()
                message = error.localizedDescription
            }
        } else {
            Text("No compatible cameras.")
        }
        Button("Refresh cameras") { action = .refreshCameras }
        Button("Disconnect") {
            session.disconnect()
            message = ""
            cameraID = ""
        }
    }

    @ViewBuilder private func devicePicker(_ inventory: [Asset]?) -> some View {
        if let assets = inventory {
            if let selected = assets.first(where: { $0.id == assetID }) ?? assets.first {
                Picker("Device", selection: Binding(get: { selected.id }, set: { assetID = $0 })) {
                    ForEach(assets) { Text($0.name.isEmpty ? $0.id : $0.name).tag($0.id) }
                }
                Button("Connect") { action = .connect(selected) }
            } else {
                Text("No devices available.")
            }
        }
        Button("Refresh devices") { action = .refreshAssets }
    }

    @ViewBuilder private var signInOptions: some View {
        if Self.deployment != nil {
            Button("Sign in with browser") { action = .signIn }
        }
        TextField("Tenant ID for exported login", text: $tenant)
        TextField("Asset ID", text: $assetID)
        Button("Open exported login") { importing = true }
            .disabled(tenant.isEmpty || assetID.isEmpty)
            .fileImporter(isPresented: $importing, allowedContentTypes: [.json]) { result in
                if case .success(let url) = result { action = .imported(url) }
            }
    }

    private func perform(_ request: Action) async {
        defer { if !Task.isCancelled { action = nil } }
        message = ""
        retryRestore = false
        do {
            switch request {
            case .restore, .signIn:
                guard let deployment = Self.deployment else { return }
                let store = try KeychainStore(settings: deployment.settings, slot: "primary")
                try await session.authenticate(settings: deployment.settings, store: store) { account in
                    if request == .restore { return try await account.restore() }
                    return try await account.signIn(redirect: deployment.redirect, using: browser)
                }
                try await session.refreshAssets()
            case .signOut:
                try await session.signOut()
            case .refreshAssets:
                try await session.refreshAssets()
            case .connect(let asset):
                try await session.connect(to: asset)
            case .refreshCameras:
                try await session.refreshCameras()
            case .imported(let url):
                let scoped = url.startAccessingSecurityScopedResource()
                defer { if scoped { url.stopAccessingSecurityScopedResource() } }
                try await session.connect(tenant: tenant, asset: assetID, login: Data(contentsOf: url))
            }
        } catch is CancellationError {
        } catch CameraError.signIn where request == .restore {
        } catch {
            guard !Task.isCancelled else { return }
            // Keep the saved session when the keychain or network is unavailable.
            retryRestore = request == .restore && session.snapshot.profile == nil
            message = (error as? CameraError)?.localizedDescription ?? "Could not complete the request."
        }
    }
}
