import SwiftUI
import UniformTypeIdentifiers
import WendyCamera

@main
struct OrchardViewer: App {
    var body: some Scene { WindowGroup { Viewer() } }
}

struct Viewer: View {
    @Environment(\.openURL) private var openURL
    @State private var account: Account?
    @State private var waiting = false
    @State private var busy = false

    // Bundle a trusted deployment file to enable the browser flow. Register
    // its HTTPS /auth/callback as a universal link for this application.
    private struct Deployment: Decodable {
        let settings: Account.Settings
        let redirect: URL
    }
    private static let deployment: Deployment? = {
        guard let url = Bundle.main.url(forResource: "Deployment", withExtension: "json"),
              let data = try? Data(contentsOf: url) else { return nil }
        return try? JSONDecoder().decode(Deployment.self, from: data)
    }()

    @State private var tenant = ""
    @State private var asset = ""
    @State private var importing = false
    @State private var login: Data?
    @State private var device: Device?
    @State private var cameras: [Camera] = []
    @State private var selected = ""
    @State private var message = ""
    @State private var player = CameraPlayer()

    var body: some View {
        VStack {
            if let device {
                Picker("Camera", selection: $selected) {
                    ForEach(cameras, id: \.id) { Text($0.name).tag($0.id) }
                }
                CameraView(player: player)
                    .task(id: selected) { await play(device, id: selected) }
                Button("Disconnect") { disconnect() }
            } else {
                TextField("Asset ID", text: $asset).disabled(waiting || busy)
                if let deployment = Self.deployment {
                    if waiting {
                        Button("Cancel sign-in") { Task { await cancel() } }
                    } else {
                        Button("Sign in with browser") { Task { await begin(deployment) } }
                            .disabled(asset.isEmpty || busy || login != nil)
                    }
                }
                TextField("Tenant ID for exported login", text: $tenant)
                Button("Open exported login") { importing = true }
                    .disabled(tenant.isEmpty || asset.isEmpty || login != nil || waiting || busy)
                    .fileImporter(isPresented: $importing, allowedContentTypes: [.json]) { result in
                        do {
                            let url = try result.get()
                            let scoped = url.startAccessingSecurityScopedResource()
                            defer { if scoped { url.stopAccessingSecurityScopedResource() } }
                            login = try Data(contentsOf: url)
                        } catch { message = "Could not read the login." }
                    }
                    .task(id: login) { if let login { await connect(login) } }
            }
            if device != nil, let account {
                Button("Sign out") {
                    disconnect()
                    Task {
                        do { try await account.signOut() }
                        catch { message = "Could not confirm sign-out." }
                        account.close()
                    }
                    self.account = nil
                }
            }
            Text(message)
        }
        .padding()
        .onOpenURL { url in
            guard waiting, let account else { return }
            waiting = false
            busy = true
            Task {
                defer { busy = false }
                do {
                    tenant = try await account.complete(callback: url).tenant
                    try await show(account.connect(asset: asset))
                } catch { report(error) }
            }
        }
        .onDisappear { disconnect() }
    }

    private func begin(_ deployment: Deployment) async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        do {
            let session = try await Account(settings: deployment.settings)
            let url = try await session.begin(email: "", redirect: deployment.redirect)
            account = session
            waiting = true
            message = "Complete sign-in in the browser."
            openURL(url) { accepted in
                if !accepted { Task { await cancel() } }
            }
        } catch { report(error) }
    }

    private func cancel() async {
        waiting = false
        let session = account
        account = nil
        message = ""
        try? await session?.cancelLogin()
        session?.close()
    }

    private func connect(_ bytes: Data) async {
        defer { login = nil }
        message = "Connecting…"
        do {
            try await show(Device.connect(tenant: tenant, asset: asset, login: bytes))
        } catch { report(error) }
    }

    private func show(_ client: Device) async throws {
        let list = try await client.cameras()
        try Task.checkCancellation()
        guard let first = list.first else { disconnect(); message = "No compatible cameras."; return }
        cameras = list
        selected = first.id
        device = client
    }

    private func play(_ client: Device, id: String) async {
        player.reset()
        message = "Opening camera…"
        do {
            let stream = try await client.open(id)
            defer { stream.close() }
            message = ""
            while !Task.isCancelled {
                let bytes = try await stream.next()
                try Task.checkCancellation()
                player.feed(bytes)
            }
        } catch { report(error) }
    }

    private func disconnect() {
        device?.close()
        account = nil
        device = nil
        player.reset()
        message = ""
    }

    private func report(_ error: Error) {
        guard !Task.isCancelled else { return }
        disconnect()
        switch error {
        case CameraError.signIn: message = "Sign in again and supply a fresh login."
        case CameraError.disconnected: message = "Connection lost. Reconnect to try again."
        default: message = "Camera unavailable. Check the device and login."
        }
    }
}
