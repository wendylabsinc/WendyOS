import AppKit
import SwiftUI

@MainActor
final class VPNModel: ObservableObject {
    enum Action: Sendable {
        case connect, disconnect, login, cancelLogin, refreshAccounts, useAccount(String)
    }

    let vpn = VPNController(extensionID: "dev.wendy.vpn.network", profileName: "Wendy Net")
    @Published private(set) var accounts: [VPNAccount] = []
    @Published private(set) var ready = false
    @Published private(set) var busy = false
    @Published private(set) var signingIn = false
    @Published private(set) var error: String?
    var account: VPNAccount? { accounts.first(where: \.active) }

    private let client = WendyNetVPNClient()
    private let actions = AsyncStream<Action>.makeStream(bufferingPolicy: .bufferingNewest(1))

    func send(_ action: Action) { actions.continuation.yield(action) }

    func run(until termination: AsyncStream<Void>) async {
        guard let worker = Bundle.main.url(forAuxiliaryExecutable: "wendy") else {
            error = "The Wendy Net worker is missing."
            for await _ in termination { break }
            return
        }
        do {
            try await client.initialize(worker: worker.path)
            ready = true
            await refreshAccounts()
        } catch {
            self.error = error.localizedDescription
            for await _ in termination { break }
            return
        }
        await withTaskGroup(of: Void.self) { children in
            children.addTask { await self.vpn.observeStatus() }
            children.addTask { await self.receiveEvents() }
            children.addTask { await self.handleActions() }
            children.addTask { for await _ in termination { break } }
            defer { children.cancelAll() }
            await children.next()
        }
        ready = false
        // Stop the OS tunnel before tearing down its loopback relay. A failed
        // stop still closes the relay, causing the extension heartbeat to exit.
        try? await vpn.stop()
        try? await client.shutdown()
    }

    private func refreshAccounts() async {
        do { accounts = try await client.accounts() }
        catch { if !Task.isCancelled { self.error = error.localizedDescription } }
    }

    private func handleActions() async {
        for await action in actions.stream {
            if Task.isCancelled { return }
            if case .refreshAccounts = action {
                await refreshAccounts()
                continue
            }
            busy = true
            error = nil
            do {
                switch action {
                case .connect:
                    guard !signingIn, account?.signedIn == true else { break }
                    if let issue = vpn.setupIssue { throw WendyError(message: issue) }
                    try await vpn.stop()
                    let configuration = try await client.start()
                    do { try await vpn.start(configuration) }
                    catch { try? await client.stop(); throw error }
                case .disconnect:
                    try await disconnect()
                case .login:
                    guard !signingIn else { break }
                    if vpn.active { try await disconnect() }
                    signingIn = true
                    do { try await client.login() }
                    catch { signingIn = false; throw error }
                case .cancelLogin:
                    try await client.cancelLogin()
                    signingIn = false
                case .useAccount(let id):
                    if vpn.active { try await disconnect() }
                    try await client.useAccount(id)
                    await refreshAccounts()
                case .refreshAccounts:
                    break
                }
            } catch {
                if !Task.isCancelled { self.error = error.localizedDescription }
            }
            busy = false
        }
    }

    private func disconnect() async throws {
        try await vpn.stop()
        try await client.stop()
    }

    private func receiveEvents() async {
        while !Task.isCancelled {
            do {
                for event in try await client.poll() {
                    switch event {
                    case .loginURL(let text):
                        if signingIn, let url = URL(string: text), url.scheme == "https" {
                            if !NSWorkspace.shared.open(url) {
                                try await client.cancelLogin()
                                signingIn = false
                                error = "Couldn’t open the Wendy Cloud sign-in page."
                            }
                        }
                    case .loginDone:
                        signingIn = false
                        await refreshAccounts()
                    case .loginError(let message):
                        signingIn = false
                        error = message
                    case .vpnError(let message):
                        if vpn.active { error = message }
                    }
                }
                try await Task.sleep(for: .milliseconds(500))
            } catch is CancellationError {
                return
            } catch {
                self.error = error.localizedDescription
                do { try await Task.sleep(for: .seconds(2)) } catch { return }
            }
        }
    }
}
