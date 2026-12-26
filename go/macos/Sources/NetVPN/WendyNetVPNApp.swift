import AppKit
import SwiftUI

@main
struct WendyNetVPNApp: App {
    @NSApplicationDelegateAdaptor(VPNAppDelegate.self) private var delegate
    @StateObject private var model = VPNModel()

    var body: some Scene {
        MenuBarExtra {
            VPNMenu(model: model, vpn: model.vpn)
        } label: {
            VPNMenuIcon(vpn: model.vpn)
                .task {
                    await model.run(until: delegate.termination.stream)
                    if delegate.quitting { NSApp.reply(toApplicationShouldTerminate: true) }
                }
        }
        .menuBarExtraStyle(.window)
    }
}

@MainActor
final class VPNAppDelegate: NSObject, NSApplicationDelegate {
    let termination = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
    private(set) var quitting = false

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        quitting = true
        termination.continuation.yield(())
        termination.continuation.finish()
        return .terminateLater
    }
}

private struct VPNMenuIcon: View {
    @ObservedObject var vpn: VPNController

    var body: some View {
        Label("Wendy Net VPN", systemImage: vpn.active ? "lock.shield.fill" : "lock.shield")
    }
}

private struct VPNMenu: View {
    @ObservedObject var model: VPNModel
    @ObservedObject var vpn: VPNController

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            HStack {
                VStack(alignment: .leading, spacing: 3) {
                    Text("Wendy Net").font(.headline)
                    Text(vpn.status).font(.subheadline).foregroundStyle(.secondary)
                }
                Spacer()
                Toggle("Wendy Net VPN", isOn: Binding(
                    get: { vpn.active }, set: { model.send($0 ? .connect : .disconnect) }
                ))
                .labelsHidden()
                .toggleStyle(.switch)
                .disabled(!model.ready || model.busy || model.signingIn || (!vpn.active && model.account?.signedIn != true))
            }

            if let message = model.error ?? vpn.connectionError ?? vpn.setupIssue {
                Label(message, systemImage: "info.circle")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                    .textSelection(.enabled)
            }

            Divider()

            HStack(alignment: .firstTextBaseline) {
                if model.signingIn {
                    ProgressView().controlSize(.small)
                    Button("Cancel sign-in") { model.send(.cancelLogin) }
                } else if let account = model.account {
                    VStack(alignment: .leading, spacing: 3) {
                        Menu {
                            ForEach(model.accounts) { option in
                                Button {
                                    model.send(.useAccount(option.id))
                                } label: {
                                    Label(option.title, systemImage: option.active ? "checkmark" : "person")
                                }
                                .disabled(option.active)
                            }
                            Divider()
                            Button("Sign in to Wendy Cloud…") { model.send(.login) }
                        } label: {
                            Text(account.title).lineLimit(1)
                        }
                        .disabled(model.busy || !model.ready)
                        .fixedSize(horizontal: false, vertical: true)
                        if !account.organization.isEmpty {
                            Text(account.organization).font(.caption).foregroundStyle(.secondary)
                                .lineLimit(1)
                        }
                    }
                } else {
                    Button("Sign in to Wendy Cloud…") { model.send(.login) }
                        .disabled(model.busy || !model.ready)
                }
                Spacer()
                Button("Quit") { NSApp.terminate(nil) }
            }
        }
        .padding(16)
        .frame(width: 310)
        .onAppear { model.send(.refreshAccounts) }
    }
}
