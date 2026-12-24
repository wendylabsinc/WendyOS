import AuthenticationServices
import SwiftUI
import UniformTypeIdentifiers
import WendyKit

@main
struct OrchardViewer: App {
    // Reopening the window must still respect any sign-out in progress.
    @State private var session = WendyClient()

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
        case restore, signIn, signOut, clearLogin, refreshAssets, refreshCameras
        case connect(Asset)
        case imported(URL)
    }

    let session: WendyClient
    @State private var action: Action?
    @State private var tenant = ""
    @State private var assetID = ""
    @State private var pickedDevice: String?
    @State private var selection = CameraSelection()
    @State private var confirmClear = false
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
                } else if state.signOutPending {
                    Text("Sign-out was incomplete. Credentials may still be saved.")
                    Button("Retry sign out") { action = .signOut }
                } else if retryRestore {
                    Button("Retry restore") { action = .restore }
                    clearButton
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
            if Self.deployment != nil, !session.snapshot.signOutPending { action = .restore }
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

    private func label(for activity: WendyClient.Activity) -> String {
        switch activity {
        case .authenticating: action == .restore ? "Restoring session…" : "Signing in…"
        case .refreshingAssets: "Loading devices…"
        case .connecting: "Connecting…"
        case .refreshingCameras: "Loading cameras…"
        case .signingOut: "Signing out…"
        @unknown default: "Working…"
        }
    }

    @ViewBuilder private func cameraPicker(_ connection: WendyClient.Connection) -> some View {
        let cameras = connection.cameras
        let selected = selection.selected(in: cameras)
        Picker("Camera", selection: $selection.id) {
            if selected == nil {
                Text("Choose a camera").tag(selection.id)
            }
            ForEach(cameras) { camera in
                Text(camera.name.isEmpty ? camera.id : "\(camera.name) (\(camera.id))")
                    .tag(Optional(camera.id))
            }
        }
        .onChange(of: cameras, initial: true) { _, inventory in selection.update(inventory) }
        if let selected {
            CameraView(device: connection.device, camera: selected) { error in
                guard session.snapshot.connection?.device === connection.device, error == .signIn else { return }
                session.close()
                message = error.localizedDescription
            }
            .id(selected.id)
        } else if selection.id != nil {
            Text("Camera unavailable. Refresh or choose another camera.")
        } else if cameras.isEmpty {
            Text("No compatible cameras.")
        }
        Button("Refresh cameras") { action = .refreshCameras }
        Button("Disconnect") {
            session.disconnect()
            message = ""
            selection = CameraSelection()
        }
    }

    @ViewBuilder private func devicePicker(_ inventory: [Asset]?) -> some View {
        if let assets = inventory {
            let selected = assets.first { $0.id == pickedDevice }
            Picker("Device", selection: $pickedDevice) {
                if selected == nil { Text("Choose a device").tag(pickedDevice) }
                ForEach(assets) { Text($0.name.isEmpty ? $0.id : $0.name).tag(Optional($0.id)) }
            }
            .onChange(of: assets, initial: true) { _, inventory in
                if pickedDevice == nil { pickedDevice = inventory.first?.id }
            }
            if let selected {
                Button("Connect") { action = .connect(selected) }
            } else if pickedDevice != nil {
                Text("Device unavailable. Refresh or choose another device.")
            } else if assets.isEmpty {
                Text("No devices available.")
            }
        }
        Button("Refresh devices") { action = .refreshAssets }
    }

    private var clearButton: some View {
        Button("Clear saved login", role: .destructive) { confirmClear = true }
            .confirmationDialog("Remove the saved login from this device?", isPresented: $confirmClear) {
                Button("Clear saved login", role: .destructive) { action = .clearLogin }
            } message: {
                Text("You will need to sign in again.")
            }
    }

    @ViewBuilder private var signInOptions: some View {
        if Self.deployment != nil {
            Button("Sign in with browser") { action = .signIn }
            clearButton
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
                pickedDevice = nil
                guard let deployment = Self.deployment else { return }
                let store = try KeychainStore(settings: deployment.settings, slot: "primary")
                try await session.authenticate(settings: deployment.settings, store: store) { account in
                    if request == .restore { return try await account.restore() }
                    return try await account.signIn(redirect: deployment.redirect, using: browser)
                }
                try await session.refreshAssets()
            case .clearLogin:
                guard let deployment = Self.deployment else { return }
                let store = try KeychainStore(settings: deployment.settings, slot: "primary")
                let owner = try await Account(settings: deployment.settings, store: store)
                defer { owner.close() }
                try await owner.signOut()
            case .signOut:
                try await session.signOut()
            case .refreshAssets:
                try await session.refreshAssets()
            case .connect(let asset):
                selection = CameraSelection()
                try await session.connect(to: asset)
                try await session.refreshCameras()
            case .refreshCameras:
                try await session.refreshCameras()
            case .imported(let url):
                selection = CameraSelection()
                let scoped = url.startAccessingSecurityScopedResource()
                defer { if scoped { url.stopAccessingSecurityScopedResource() } }
                try await session.connect(tenant: tenant, asset: assetID, login: Data(contentsOf: url))
                try await session.refreshCameras()
            }
        } catch is CancellationError {
        } catch WendyClientError.signIn where request == .restore {
        } catch {
            guard !Task.isCancelled else { return }
            // Keep the saved session when the keychain or network is unavailable.
            if request == .clearLogin {
                retryRestore = true
                message = "Could not clear the saved login. Credentials may still be saved."
                return
            }
            retryRestore = request == .restore && session.snapshot.profile == nil
            message = (error as? WendyClientError)?.localizedDescription ?? "Could not complete the request."
        }
    }
}
