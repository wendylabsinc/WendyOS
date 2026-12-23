#if os(macOS)
    import SwiftUI
    import WendyHost

    struct InstallView: View {
        @ObservedObject var session: InstallSession
        @Environment(\.dismiss) private var dismiss
        enum Action { case refresh, next, verify }
        @State private var action: Action?
        @State private var stopConfirmation = false
        @State private var linux = true
        var discover: () -> Void

        private var stages: [InstallSession.Step] {
            session.board == .other ? [.choose, .prepare, .boot] : InstallSession.Step.allCases
        }

        var body: some View {
            HStack(spacing: 0) {
                sidebar
                Divider()
                VStack(spacing: 0) {
                    ScrollView {
                        VStack(alignment: .leading, spacing: 20) {
                            content
                            if let error = session.error { warning(error) }
                        }
                        .frame(maxWidth: 680, alignment: .leading)
                        .padding(30)
                        .frame(maxWidth: .infinity)
                    }.id(session.step)
                        .disabled(action != nil)
                    Divider()
                    HStack(spacing: 12) {
                        Button("Close") { dismiss() }.disabled(session.running)
                        Spacer()
                        if action != nil { ProgressView().controlSize(.small) }
                        controls.disabled(action != nil)
                    }.padding(18)
                }
            }
            .frame(minWidth: 810, idealWidth: 900, minHeight: 560, idealHeight: 636)
            .interactiveDismissDisabled(session.running)
            .onDisappear { session.reset() }
            .task(id: action) {
                guard let action else { return }
                defer { self.action = nil }
                session.error = nil
                do {
                    switch action {
                    case .refresh: try await session.refresh()
                    case .next: try await session.next()
                    case .verify: await session.verify()
                    }
                } catch {
                    if !Task.isCancelled { session.error = error.localizedDescription }
                }
            }
            .task(id: session.step) { await session.monitor() }
            .alert("Stop installation?", isPresented: $stopConfirmation) {
                Button("Keep installing", role: .cancel) {}
                Button("Stop", role: .destructive) {
                    if let plan = session.plan {
                        session.stopping = true
                        HardwareInstaller.cancel(ticket: plan.ticket)
                    }
                }
            } message: {
                Text(
                    "An interrupted write can leave the device unable to boot. You may need to install again."
                )
            }
        }

        private var sidebar: some View {
            VStack(alignment: .leading, spacing: 12) {
                Label("Install Wendy", systemImage: "arrow.down.circle.fill")
                    .font(.title3.bold()).padding(.bottom, 16)
                ForEach(Array(stages.enumerated()), id: \.offset) { index, step in
                    let current = session.step == step
                    let done = session.step.rawValue > step.rawValue
                    HStack(spacing: 10) {
                        Image(
                            systemName: done
                                ? "checkmark.circle.fill"
                                : "\(index + 1).circle\(current ? ".fill" : "")"
                        )
                        .font(.title3)
                        .foregroundStyle(current || done ? Color.accentColor : .secondary)
                        Text(step.title).fontWeight(current ? .semibold : .regular)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading).padding(9)
                    .background(
                        Color.accentColor.opacity(current ? 0.12 : 0),
                        in: .rect(cornerRadius: 9)
                    )
                }
                Spacer()
                Link(destination: session.guide.documentation) {
                    Label("Installation guide", systemImage: "arrow.up.right.square")
                }
            }
            .padding(.horizontal, 18).padding(.vertical, 28).frame(width: 204)
            .background(.thinMaterial)
        }

        private func heading(_ title: String, _ detail: String) -> some View {
            VStack(alignment: .leading, spacing: 6) {
                Text(title).font(.title.bold())
                Text(detail).foregroundStyle(.secondary)
            }
        }

        private func warning(_ text: String) -> some View {
            Label {
                Text(text).fixedSize(horizontal: false, vertical: true).textSelection(.enabled)
            } icon: {
                Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(.orange)
            }.padding(12).frame(maxWidth: .infinity, alignment: .leading)
                .background(.orange.opacity(0.09), in: .rect(cornerRadius: 10))
        }

        @ViewBuilder private var content: some View {
            switch session.step {
            case .choose:
                heading("Choose a device", "Select your board, then choose how to install Wendy.")
                LazyVGrid(columns: [GridItem(.flexible()), GridItem(.flexible())], spacing: 8) {
                    ForEach(InstallBoard.allCases) { board in
                        let selected = session.board == board
                        Button {
                            session.select(board)
                        } label: {
                            HStack {
                                Text(board.title).fontWeight(.medium).multilineTextAlignment(
                                    .leading
                                )
                                Spacer()
                                Image(systemName: selected ? "checkmark.circle.fill" : "circle")
                                    .foregroundStyle(
                                        selected ? Color.accentColor : .secondary.opacity(0.5)
                                    )
                            }
                            .padding(.horizontal, 12).frame(maxWidth: .infinity, minHeight: 46)
                            .background(
                                selected
                                    ? Color.accentColor.opacity(0.09) : .secondary.opacity(0.05),
                                in: .rect(cornerRadius: 10)
                            )
                            .overlay(
                                RoundedRectangle(cornerRadius: 10).stroke(
                                    selected ? Color.accentColor : .secondary.opacity(0.2)
                                )
                            )
                            .contentShape(Rectangle())
                        }.buttonStyle(.plain).accessibilityAddTraits(selected ? .isSelected : [])
                    }
                }
                if session.board.methods.count > 1 {
                    Picker("Installation method", selection: $session.method) {
                        ForEach(session.board.methods) { Text($0.title).tag($0) }
                    }
                } else {
                    Label(session.method.title, systemImage: "info.circle").foregroundStyle(
                        .secondary
                    )
                }
            case .prepare:
                heading(session.board.title, session.method.title)
                if session.board == .lite {
                    HStack(spacing: 24) {
                        Image(systemName: "laptopcomputer")
                        Image(systemName: "cable.connector.horizontal").foregroundStyle(.secondary)
                        Image(systemName: "cpu")
                    }
                    .font(.system(size: 38, weight: .light)).foregroundStyle(.tint)
                    .frame(maxWidth: .infinity).padding(.vertical, 24)
                    .background(.tint.opacity(0.07), in: .rect(cornerRadius: 14))
                    .accessibilityHidden(true)
                }
                InstallGuidanceView(guide: session.guide)
                if session.board == .other {
                    Picker("Operating system", selection: $linux) {
                        Text("Linux").tag(true)
                        Text("macOS").tag(false)
                    }.pickerStyle(.segmented)
                    Text(HardwareInstaller.agentCommand(linux: linux)).font(.body.monospaced())
                        .textSelection(.enabled).padding().background(
                            .quaternary,
                            in: .rect(cornerRadius: 10)
                        )
                }
            case .configure: settings
            case .review:
                if let plan = session.plan {
                    heading("Review installation", session.board.title)
                    GroupBox {
                        VStack(alignment: .leading, spacing: 12) {
                            Text(plan.title).font(.headline)
                            if !plan.detail.isEmpty {
                                Text(plan.detail).foregroundStyle(.secondary)
                            }
                            Divider()
                            Grid(alignment: .leading, horizontalSpacing: 18, verticalSpacing: 8) {
                                if session.board == .lite {
                                    summaryRow("Source commit", String(plan.version.prefix(12)))
                                        .help(plan.version)
                                    ForEach(session.history, id: \.question) { field in
                                        summaryRow(
                                            field.title,
                                            session.answers[field.question] ?? ""
                                        )
                                    }
                                } else {
                                    summaryRow("Release", plan.version)
                                    summaryRow("Method", session.method.title)
                                    summaryRow("Device access", "Unsecured / Open")
                                }
                                if !session.name.isEmpty { summaryRow("Device name", session.name) }
                                summaryRow("Wi-Fi", session.wifiSummary)
                            }
                        }.padding(10).textSelection(.enabled)
                    }
                    ForEach(plan.warnings, id: \.self) { warning($0) }
                    warning(session.guide.eraseScope)
                    TextField("Type ERASE to confirm", text: $session.confirmation)
                        .textFieldStyle(.roundedBorder).disableAutocorrection(true)
                }
            case .progress:
                heading(
                    session.running ? "Installing Wendy" : "Installation stopped",
                    session.board.title
                )
                if session.running {
                    Text(session.plan?.title ?? "").font(.headline)
                    if let percent = session.detail.split(separator: " ").last,
                        percent.hasSuffix("%"),
                        let value = Double(percent.dropLast()), (0...100).contains(value)
                    {
                        ProgressView(value: value, total: 100)
                    } else {
                        ProgressView().progressViewStyle(.linear)
                    }
                    Text(session.detail).font(.body.weight(.medium)).textSelection(.enabled)
                    Label(
                        "Leave the device connected and powered on.",
                        systemImage: "cable.connector"
                    )
                    .foregroundStyle(.secondary)
                }
            case .boot:
                heading(
                    session.installed ? "Installation complete" : "Verify first boot",
                    session.board.title
                )
                if session.installed && session.board == .lite {
                    if !session.usbVerified {
                        warning(
                            "Firmware written. A USB-UART adapter can’t verify startup. Check the board before continuing."
                        )
                    } else {
                        GroupBox {
                            VStack(alignment: .leading, spacing: 12) {
                                Label(
                                    "First boot verified over USB",
                                    systemImage: "checkmark.seal.fill"
                                )
                                .font(.headline).foregroundStyle(.green)
                                Text(session.question?.title ?? session.board.title)
                                Text(
                                    "The running firmware matches the selected version and build settings."
                                )
                                .foregroundStyle(.secondary)
                            }.padding(10).frame(maxWidth: .infinity, alignment: .leading)
                        }
                    }
                    Label(
                        "Keep the board powered on and select Discover devices to finish setup.",
                        systemImage: "antenna.radiowaves.left.and.right"
                    )
                } else if session.installed {
                    InstallGuidanceView(guide: session.guide, boot: true)
                }
                if session.board != .lite {
                    Grid(alignment: .leading, horizontalSpacing: 16, verticalSpacing: 12) {
                        field("Device address", "Hostname or IP", $session.address)
                        if session.board != .other {
                            field("WendyOS version", "Expected version", $session.version).disabled(
                                session.installed
                            )
                        }
                    }
                    Toggle("Check cloud enrollment", isOn: $session.requireEnrollment)
                    if session.verified {
                        Label("First boot verified", systemImage: "checkmark.seal.fill")
                            .foregroundStyle(.green)
                    }
                    if let error = session.verificationError { warning(error) }
                }
            }
        }

        private func summaryRow(_ title: String, _ value: String) -> some View {
            GridRow {
                Text(title).foregroundStyle(.secondary)
                Text(value).fixedSize(horizontal: false, vertical: true)
            }
        }

        private func field(_ title: String, _ hint: String, _ binding: Binding<String>) -> some View
        {
            GridRow {
                Text(title)
                TextField(hint, text: binding).labelsHidden().accessibilityLabel(title)
                    .textFieldStyle(.roundedBorder)
            }
        }

        private var settings: some View {
            VStack(alignment: .leading, spacing: 18) {
                heading("Installation settings", session.board.title)
                Grid(alignment: .leading, horizontalSpacing: 16, verticalSpacing: 12) {
                    if session.needsTarget {
                        GridRow {
                            Text(session.board == .lite ? "Serial port" : "Drive")
                            HStack {
                                Picker(
                                    session.board == .lite ? "Serial port" : "Drive",
                                    selection: $session.target
                                ) {
                                    Text("Choose…").tag("")
                                    if let choices = session.choices {
                                        ForEach(choices.options.indices, id: \.self) { i in
                                            Text(choices.labels[i]).tag(choices.options[i])
                                        }
                                    }
                                }
                                .labelsHidden().frame(maxWidth: .infinity, alignment: .leading)
                                Button {
                                    action = .refresh
                                } label: {
                                    Image(systemName: "arrow.clockwise")
                                }
                                .help("Refresh devices").accessibilityLabel("Refresh devices")
                            }
                        }
                        if session.choices?.options.isEmpty == true {
                            Text("Connect a device, then refresh the list.").foregroundStyle(
                                .secondary
                            ).gridCellColumns(2)
                        }
                    }
                    if let question = session.question {
                        GridRow {
                            Text("Release")
                            Text(
                                (session.version.isEmpty ? "Latest stable" : session.version)
                                    + " · " + question.version.prefix(12)
                            )
                            .textSelection(.enabled).help(question.version)
                        }
                    } else {
                        field("Release", "Latest stable", $session.version)
                    }
                    field("Device name", "Optional", $session.name)
                    field("Wi-Fi network", "Optional", $session.ssid)
                    if !session.ssid.isEmpty {
                        GridRow {
                            Color.clear.gridCellUnsizedAxes([.horizontal, .vertical])
                            Toggle("Open network", isOn: $session.openNetwork)
                                .toggleStyle(.checkbox)
                                .help("Select only if this network requires no password.")
                        }
                        if !session.openNetwork {
                            GridRow {
                                Text("Password")
                                SecureField("Required", text: $session.password)
                                    .textFieldStyle(.roundedBorder)
                                    .accessibilityLabel("Wi-Fi password")
                            }
                        }
                    }
                }
                if session.method != .serial {
                    Divider()
                    Text("Device access").font(.headline)
                    warning(
                        "Anyone who can reach this device can use it, even on password-protected Wi-Fi. For Cloud enrollment or private ownership on supported devices, use wendy os install in Terminal."
                    )
                    Toggle("Allow Unsecured / Open device access", isOn: $session.acceptOpenAccess)
                        .toggleStyle(.checkbox)
                }
                if session.board == .lite {
                    Divider()
                    if let q = session.question {
                        if q.question.isEmpty {
                            Label(q.title, systemImage: "checkmark.circle.fill").foregroundStyle(
                                .tint
                            )
                        } else {
                            Text(q.title).font(.headline)
                            if q.options.isEmpty {
                                TextField(q.title, text: $session.answer).textFieldStyle(
                                    .roundedBorder
                                )
                            } else {
                                Picker(q.title, selection: $session.answer) {
                                    Text("Choose…").tag("")
                                    ForEach(q.options, id: \.self) { Text($0).tag($0) }
                                }.labelsHidden()
                            }
                        }
                        ForEach(q.warnings, id: \.self) { warning($0) }
                        Button("Reset board settings") { session.clearProfile() }
                            .buttonStyle(.link)
                    } else {
                        Text(
                            "Choose the board profile next. Wendy Lite builds locally with ESP-IDF and may download build tools and dependencies."
                        )
                        .foregroundStyle(.secondary)
                    }
                }
            }
        }

        @ViewBuilder private var controls: some View {
            switch session.step {
            case .choose:
                if session.board != .lite {
                    Button("Verify existing installation") { session.step = .boot }
                }
                Button("Continue") { session.step = .prepare }.keyboardShortcut(.defaultAction)
            case .prepare:
                Button("Back") { session.step = .choose }
                Button("Continue") {
                    if session.board == .other {
                        session.step = .boot
                    } else {
                        session.step = .configure
                        action = .refresh
                    }
                }.keyboardShortcut(.defaultAction)
            case .configure:
                Button("Back") { session.backFromSettings() }
                let profile = session.board == .lite && session.question?.question.isEmpty != true
                Button(profile ? "Continue" : "Review") { action = .next }
                    .disabled(!session.wifiReady || !session.accessReady)
                    .disabled(
                        profile
                            ? (session.question != nil && session.answer.isEmpty)
                            : (session.needsTarget && session.target.isEmpty)
                    )
                    .keyboardShortcut(.defaultAction)
            case .review:
                Button("Back") {
                    session.discard()
                    session.error = nil
                    session.step = .configure
                }
                Button("Erase and install", role: .destructive) { session.start() }
                    .disabled(session.confirmation != "ERASE")
            case .progress:
                if session.running {
                    Button("Stop…") { stopConfirmation = true }.disabled(session.stopping)
                } else {
                    Button("Start over") { session.reset() }
                }
            case .boot:
                Button("Start over") { session.reset() }
                Button("Discover devices") {
                    dismiss()
                    discover()
                }
                if session.board != .lite {
                    Button("Verify") { action = .verify }.disabled(session.bootRequest == nil)
                }
            }
        }
    }
#endif
