#if WENDY_COMPANION_SDK
internal import CWendyHost
#endif
@_spi(Bridge) import WendyHost
import SwiftUI

struct ChatModelOption: Identifiable {
    let id, name: String
    var port: UInt32 = 11434
    var unavailableReason = ""
    var displayName: String { Self.readableName(name.isEmpty ? id : name) }
    static func readableName(_ identifier: String) -> String {
        let parts = identifier.components(separatedBy: ":")
        var value = parts[0].components(separatedBy: "/").last ?? identifier
        if !identifier.contains("/"), parts.count > 1,
           parts[1].range(of: #"^\d+(?:\.\d+)?[bBmM]$"#, options: .regularExpression) != nil {
            value += "-" + parts[1].uppercased()
        }
        value = value.replacingOccurrences(of: #"(?i)\.gguf$|[-_]GGUF$"#, with: "", options: .regularExpression)
        value = value.replacingOccurrences(of: #"(?i)[-_.](?:Q[2-8](?:_[A-Z0-9]+)*|IQ[1-4](?:_[A-Z0-9]+)*|BF16|F16|F32)$"#, with: "", options: .regularExpression)
        value = value.replacingOccurrences(of: "-", with: " ").replacingOccurrences(of: "_", with: " ")
        for family in ["Qwen", "Llama", "Gemma", "Phi", "Nemotron"] {
            value = value.replacingOccurrences(of: "(?i)\\b" + family + "(?=[0-9]|\\b)", with: family + " ", options: .regularExpression)
        }
        value = value.replacingOccurrences(of: #"(?i)[\s·]+(\d+(?:\.\d+)?B)\b"#, with: " · $1", options: .regularExpression)
        value = value.replacingOccurrences(of: #"\s+"#, with: " ", options: .regularExpression).trimmingCharacters(in: .whitespaces)
        return value.isEmpty ? identifier : value
    }
}
struct ChatDeviceCard: Identifiable {
    let kind, title: String
    let camera: UInt32
    var episode: String = ""
    var id: String { kind + String(camera) + episode }
}
struct ChatMessage: Identifiable {
    let id = UUID()
    let isUser: Bool
    var text: String
    var trace = ""
    var interrupted = false
    var cards: [ChatDeviceCard] = []
}
struct ChatApproval: Identifiable {
    let id: UInt64
    let action, app: String
    var isNotificationPermission: Bool { action == "enable_campaign_notifications" }
    var isCampaign: Bool { action == "create_person_detection_campaign" }
    var title: String { isNotificationPermission ? "Allow campaign notifications?" : isCampaign ? "Create person-detection campaign?" : "Allow device action?" }
    var confirmLabel: String { isNotificationPermission ? "Allow notifications" : isCampaign ? "Create campaign" : "Confirm" }
    var arguments: [String: Any] {
        guard let data = app.data(using: .utf8), let args = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return [:] }
        return args
    }
    var campaignName: String { arguments[isCampaign ? "name" : "campaign"] as? String ?? "this campaign" }
    var cameraName: String {
        let name = arguments["camera"] as? String ?? "Unknown camera"
        return name == "*" ? "All current and future cameras" : name
    }
    var clipSummary: String { "\(arguments["before_seconds"] as? Int ?? 0)s before · \(arguments["after_seconds"] as? Int ?? 0)s after detection" }
}

private struct ChatApprovalView: View {
    let approval: ChatApproval
    let deviceName: String
    let resolve: (Bool) -> Void
    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Label(approval.title, systemImage: approval.isNotificationPermission ? "bell.badge" : approval.isCampaign ? "person.crop.rectangle" : "hand.raised")
                .font(.headline)
            Text(deviceName).font(.caption).foregroundStyle(.secondary)
            if approval.isNotificationPermission {
                Text("Allow “\(approval.campaignName)” to send notifications through Wendy Cloud?")
                Text("Applies across devices using this campaign in this device’s organization. This permission does not upload recordings.")
                    .font(.caption).foregroundStyle(.secondary)
                NotificationReceivingView()
            } else if approval.isCampaign {
                VStack(alignment: .leading, spacing: 10) {
                    detailRow("Name", value: approval.campaignName)
                    detailRow("Camera", value: approval.cameraName)
                    detailRow("Recording", value: approval.clipSummary)
                    detailRow("Notifications", value: approval.arguments["notify"] as? Bool == true ? "Ask for permission next" : "Off")
                    detailRow("Upload clips", value: approval.arguments["upload"] as? Bool == true ? "Automatically" : "Off")
                }.font(.callout).padding(.vertical, 4)
                Text("Starts person detection and records clips on the device. The device may download a detection model.")
                    .font(.caption).foregroundStyle(.secondary)
                DisclosureGroup("Detection settings") {
                    VStack(alignment: .leading, spacing: 10) {
                        detailRow("Confidence", value: String(format: "%.0f%%", (approval.arguments["threshold"] as? Double ?? 0) * 100))
                        detailRow("Alert interval", value: "\(approval.arguments["cooldown_seconds"] as? Int ?? 0) seconds")
                    }.padding(.top, 8)
                }.font(.caption)
            } else {
                Text(approval.action.replacingOccurrences(of: "_", with: " ").capitalized).font(.callout)
                DisclosureGroup("Details") {
                    ScrollView { Text(approval.app).font(.caption.monospaced()).textSelection(.enabled) }.frame(maxHeight: 120)
                }.font(.caption)
            }
            Divider().padding(.vertical, 4)
            HStack {
                Spacer()
                Button("Cancel") { resolve(false) }.buttonStyle(.bordered)
                Button(approval.confirmLabel) { resolve(true) }.buttonStyle(.borderedProminent)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(20).background(PlatformColors.control, in: RoundedRectangle(cornerRadius: 14))
        .overlay(RoundedRectangle(cornerRadius: 14).strokeBorder(PlatformColors.separator.opacity(0.5)))
    }

    private func detailRow(_ label: String, value: String) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 16) {
            Text(label).foregroundStyle(.secondary).frame(width: 100, alignment: .leading)
            Text(value).frame(maxWidth: .infinity, alignment: .leading)
        }.fixedSize(horizontal: false, vertical: true)
    }
}
struct ChatProgress { let cards: [ChatDeviceCard]; let text, error, activity, trace: String; let done: Bool; let approval: ChatApproval? }

extension GoClient {
    func chatModels(session: UInt64, port: UInt32) async throws -> [ChatModelOption] {
        try await performModelRequest {
            guard let p = WDChatModels(session, port) else { throw WendyError(message: "Missing model list.") }
            defer { WDChatModelsFree(p) }; try Self.check(p.pointee.status)
            return UnsafeBufferPointer(start: p.pointee.items, count: p.pointee.count).map { ChatModelOption(id: Self.string($0.id), name: Self.string($0.name), port: $0.port, unavailableReason: Self.string($0.unavailable_reason)) }
        }
    }
    func startChat(session: UInt64, turn: UInt64, port: UInt32, model: String, messages: [ChatMessage]) async throws {
        try await perform {
            let strings = CStringStorage(); defer { withExtendedLifetime(strings) {} }
            var input = messages.map { WDChatMessage(role: $0.isUser ? WD_CHAT_USER : WD_CHAT_ASSISTANT, text: strings.add($0.text)) }
            try input.withUnsafeMutableBufferPointer { try Self.finish(WDStartChat(session, turn, port, strings.add(model), $0.baseAddress, $0.count)) }
        }
    }
    func pollChat(session: UInt64, turn: UInt64) async throws -> ChatProgress {
        try await perform {
            guard let p = WDPollChat(session, turn) else { throw WendyError(message: "Missing chat response.") }
            defer { WDChatFree(p) }; try Self.check(p.pointee.status)
            let value = p.pointee
            let approval = value.approval_id == 0 ? nil : ChatApproval(id: value.approval_id, action: Self.string(value.approval_action), app: Self.string(value.approval_app))
            let cards = UnsafeBufferPointer(start: value.cards, count: value.card_count).map { ChatDeviceCard(kind: Self.string($0.kind), title: Self.string($0.title), camera: $0.camera, episode: Self.string($0.episode)) }
            return ChatProgress(cards: cards, text: Self.string(value.text), error: Self.string(value.error), activity: Self.string(value.activity), trace: Self.string(value.trace), done: value.done != 0, approval: approval)
        }
    }
    func resolveChatApproval(session: UInt64, turn: UInt64, approval: UInt64, allow: Bool) async throws {
        try await perform { try Self.finish(WDResolveChatApproval(session, turn, approval, allow ? 1 : 0)) }
    }
    func stopChat(session: UInt64, turn: UInt64) async throws { try await perform(unlessCancelled: false) { try Self.finish(WDStopChat(session, turn)) } }
}

@MainActor final class DeviceChatModel: ObservableObject {
    let session: UInt64
    var onDeviceDiscovery: (([ChatModelOption]) -> Void)?
    var onDeviceModelUsed: ((String) -> Void)?
    @Published private(set) var inference: ChatInference = .device
    @Published private(set) var cloudProvider: ChatCloudProvider = .openai
    @Published private(set) var hasCloudKey = false
    private let credentials: any ChatCredentialStore
    private var discoveryGeneration: UInt64 = 0
    @Published var port = "11434"
    @Published var models: [ChatModelOption] = []
    @Published var model = "" {
        didSet {
            if inference == .device, let selected = models.first(where: { $0.id == model }) {
                port = String(selected.port); loadedPort = selected.port
            }
        }
    }
    @Published var messages: [ChatMessage] = []
    @Published var prompt = ""
    @Published var loading = false
    @Published var streaming = false
    @Published private(set) var activeResponseID: UUID?
    @Published var error: String?
    @Published var activity = ""
    @Published var approval: ChatApproval?
    @Published var resolvingApproval = false
    @Published private(set) var unreadReplies = 0
    var isPresented = false
    func setPresented(_ presented: Bool) {
        isPresented = presented
        if presented { unreadReplies = 0 }
    }
    func receivedReply() { if !isPresented { unreadReplies += 1 } }
    @Published private(set) var turn: UInt64 = 0
    private var loadedPort: UInt32?
    private let discoverModels: (UInt64, UInt32) async throws -> [ChatModelOption]
    init(session: UInt64, credentials: any ChatCredentialStore = ChatKeychain(), discoverModels: @escaping (UInt64, UInt32) async throws -> [ChatModelOption] = { try await GoClient.shared.chatModels(session: $0, port: $1) }) {
        self.session = session; self.credentials = credentials; self.discoverModels = discoverModels
    }
    var portNumber: UInt32? { guard let p = UInt32(port), (1...65535).contains(p) else { return nil }; return p }
    var unavailableReason: String { models.first { $0.id == model }?.unavailableReason ?? "" }
    var canSend: Bool { unavailableReason.isEmpty && !streaming && !loading && !model.isEmpty && (inference == .cloud ? hasCloudKey : portNumber == loadedPort) && !prompt.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
    func discoverIfNeeded() async {
        guard !loading, inference == .cloud ? models.isEmpty : loadedPort == nil else { return }
        await discover()
    }
    func discover() async {
        guard !streaming, !loading else { return }
        let selectedModel = model, generation = discoveryGeneration
        let source = inference, provider = cloudProvider, port = portNumber
        loading = true; error = nil
        defer { if generation == discoveryGeneration { loading = false } }
        do {
            let result: [ChatModelOption]
            if source == .cloud {
                guard let key = try credentials.read(provider) else { hasCloudKey = false; return }
                hasCloudKey = true
                result = try await GoClient.shared.hostedChatModels(provider: provider, key: key)
            } else {
                guard let port else { return }
                result = try await discoverModels(session, port)
            }
            guard !Task.isCancelled, generation == discoveryGeneration, source == inference,
                  source == .cloud || portNumber == port else { return }
            models = result
            model = result.contains { $0.id == selectedModel } ? selectedModel : (result.first?.id ?? "")
            if source == .device {
                loadedPort = result.isEmpty ? nil : portNumber
                onDeviceDiscovery?(result)
            }
        } catch { if !Task.isCancelled, generation == discoveryGeneration { self.error = error.localizedDescription } }
    }
    func send() {
        guard canSend else { return }
        if inference == .device { onDeviceModelUsed?(model) }
        // Each request owns its history and cannot switch models mid-generation.
        let text = prompt.trimmingCharacters(in: .whitespacesAndNewlines)
        prompt = ""; error = nil; streaming = true
        messages.append(ChatMessage(isUser: true, text: text))
        messages.append(ChatMessage(isUser: false, text: ""))
        activeResponseID = messages.last?.id
        turn = UInt64.random(in: 1...UInt64.max)
    }

    /// SwiftUI owns this task. Stop, device replacement and view removal cancel it.
    func respond() async {
        guard turn != 0, streaming,
              let index = messages.firstIndex(where: { $0.id == activeResponseID }) else { return }
        let request = turn
        let history = messages.filter { $0.isUser || !$0.text.isEmpty }
        let selectedModel = model, source = inference, provider = cloudProvider
        let port = portNumber
        defer {
            if turn == request {
                streaming = false; activeResponseID = nil; approval = nil; activity = ""
            }
        }
        do {
            try Task.checkCancellation()
            if source == .cloud {
                guard let key = try credentials.read(provider) else { throw WendyError(message: "Add your API key in Cloud models.") }
                try await GoClient.shared.startHostedChat(session: session, turn: request, provider: provider, model: selectedModel, key: key, messages: history)
            } else {
                guard let port else { throw WendyError(message: "Choose a valid device model port.") }
                try await GoClient.shared.startChat(session: session, turn: request, port: port, model: selectedModel, messages: history)
            }
            while !Task.isCancelled && turn == request {
                let result = try await GoClient.shared.pollChat(session: session, turn: request)
                guard turn == request, !Task.isCancelled else { break }
                messages[index].text = result.text
                messages[index].trace = result.trace
                messages[index].cards = result.cards
                activity = result.activity; approval = result.approval
                if !result.error.isEmpty { error = result.error }
                if result.done {
                    if !result.text.isEmpty || !result.cards.isEmpty || !result.error.isEmpty { receivedReply() }
                    break
                }
                try await Task.sleep(for: .milliseconds(100))
            }
        } catch {
            if !Task.isCancelled && turn == request { self.error = error.localizedDescription; receivedReply() }
        }
        // This cleanup remains in the owning task and is allowed after cancellation.
        try? await GoClient.shared.stopChat(session: session, turn: request)
    }
    func resolve(_ pending: ChatApproval, allow: Bool) async {
        guard approval?.id == pending.id, !resolvingApproval else { return }
        resolvingApproval = true
        defer { resolvingApproval = false }
        let request = turn
        do {
            try await GoClient.shared.resolveChatApproval(session: session, turn: request, approval: pending.id, allow: allow)
            if turn == request && approval?.id == pending.id { approval = nil }
        } catch { if turn == request { self.error = error.localizedDescription } }
    }
    func isWaiting(for message: ChatMessage) -> Bool {
        streaming && activeResponseID == message.id && message.text.isEmpty && message.cards.isEmpty && approval == nil
    }
    func stop() {
        turn = 0
        if let index = messages.firstIndex(where: { $0.id == activeResponseID }) {
            messages[index].interrupted = true
        }
        streaming = false; activeResponseID = nil; approval = nil; activity = ""
    }
    func clear() { stop(); messages = []; error = nil; unreadReplies = 0 }
    func selectInference(_ source: ChatInference) {
        guard source != inference else { return }
        resetInference(); inference = source
        if source == .cloud { refreshCloudKey() }
    }
    func selectProvider(_ provider: ChatCloudProvider) {
        guard provider != cloudProvider else { return }
        resetInference(); cloudProvider = provider; refreshCloudKey()
    }
    private func resetInference() {
        clear(); prompt = ""; discoveryGeneration &+= 1; loading = false
        models = []; model = ""; loadedPort = nil
    }
    /// Explicit suggestion selection starts a fresh check, invalidating any older discovery.
    func verifySuggestedModel(_ name: String?, port: UInt32?) async {
        resetInference()
        inference = .device
        if let port { self.port = String(port) }
        await discover()
        if !Task.isCancelled, let name, models.contains(where: { $0.id == name && $0.unavailableReason.isEmpty }) {
            model = name
        }
    }
    func refreshCloudKey() {
        do { hasCloudKey = try credentials.read(cloudProvider) != nil }
        catch { hasCloudKey = false; self.error = error.localizedDescription }
    }
    func saveCloudKey(_ key: String) -> Bool {
        do { try credentials.save(key, for: cloudProvider); resetInference(); hasCloudKey = true; return true }
        catch { self.error = error.localizedDescription; return false }
    }
    func removeCloudKey() {
        do { try credentials.remove(cloudProvider); resetInference(); hasCloudKey = false }
        catch { self.error = error.localizedDescription }
    }
    func useModel(_ name: String, port: UInt32) {
        selectInference(.device)
        clear(); self.port = String(port); loadedPort = port
        models.removeAll { $0.id == name }
        models.append(ChatModelOption(id: name, name: name, port: port))
        model = name
    }
}

struct DeviceChatView: View {
    @State private var actions = AsyncActions()
    let deviceName: String
    @ObservedObject var chat: DeviceChatModel
    var ownsResponse = true
    var chooseAIDevice: (() -> Void)? = nil
    @State private var showingCloud = false
    @State private var showingLibrary = false
    @State private var showingConnection = false
    @State private var showingConnectionDetails = false
    private var modelName: String { chat.models.first { $0.id == chat.model }?.displayName ?? ChatModelOption.readableName(chat.model) }
    var body: some View {
        // The transcript and multiline composer must use the detail pane's
        // viewport. Letting their ideal sizes drive the hosting window can
        // repeatedly grow and remeasure the window when this tab appears.
        GeometryReader { viewport in
            actionContent.frame(width: viewport.size.width, height: viewport.size.height)
                #if os(iOS)
                .tint(MobileLensStyle.green)
                #endif
        }.task { await actions.run() }
            .sheet(isPresented: $showingConnectionDetails) {
                VStack(alignment: .leading, spacing: 16) {
                    Text("Connection details").font(.title2)
                    ScrollView {
                        Text(PresentedFailure(chat.error ?? chat.unavailableReason).details)
                            .font(.caption.monospaced()).textSelection(.enabled)
                            .frame(maxWidth: .infinity, alignment: .leading)
                    }.frame(height: 260)
                    HStack { Spacer(); Button("Done") { showingConnectionDetails = false }.keyboardShortcut(.defaultAction) }
                }.padding(24).frame(idealWidth: 560, maxWidth: 560)
            }
    }

    @ViewBuilder private var actionContent: some View {
        VStack(spacing: 0) {
            #if !os(iOS)
            Picker("Inference", selection: Binding(get: { chat.inference }, set: { source in
                chat.selectInference(source)
                if source == .cloud { showingCloud = true }
                else { actions.submit { await chat.discover() } }
            })) {
                ForEach(ChatInference.allCases, id: \.self) { Text($0.title).tag($0) }
            }.pickerStyle(.segmented).padding(.horizontal, 16).padding(.bottom, 10)
                .disabled(chat.streaming).accessibilityIdentifier("chat.inference")
            HStack(spacing: 12) {
                Label("Wendy Chat", systemImage: "bubble.left.and.bubble.right").font(.headline)
                Spacer()
                Picker("Model", selection: $chat.model) {
                    Text(chat.models.isEmpty ? "Find a model" : "Choose a model").tag("")
                    ForEach(chat.models) { Text($0.displayName).tag($0.id) }
                }.frame(maxWidth: 260).disabled(chat.streaming || chat.loading)
                Button(chat.inference == .device ? "Browse models" : "Cloud models & API key") {
                    if chat.inference == .device { showingLibrary = true } else { showingCloud = true }
                }.disabled(chat.streaming)
                Button { chat.clear() } label: { Label("New chat", systemImage: "square.and.pencil") }.help("New chat")
                OverflowMenu {
                    Button(chat.inference == .device ? "Connection settings" : "Cloud settings") {
                        if chat.inference == .device { showingConnection = true } else { showingCloud = true }
                    }
                    Button("Refresh models") { actions.submit { await chat.discover() } }
                }
                    .help("Chat options").disabled(chat.streaming)
                    .accessibilityLabel("Chat options")
                    .popover(isPresented: $showingConnection, attachmentAnchor: .rect(.bounds), arrowEdge: .top) {
                        VStack(alignment: .leading, spacing: 12) {
                            Text("Connection settings").font(.headline)
                            LabeledContent("Device", value: deviceName)
                            LabeledContent("Server port") { TextField("11434", text: $chat.port).frame(width: 90) }
                            Button("Find models") { actions.submit { await chat.discover(); if chat.error == nil { showingConnection = false } } }
                                .disabled(chat.streaming || chat.loading || chat.portNumber == nil)
                        }.padding(20).frame(width: 320)
                            .onExitCommand { showingConnection = false }
                    }
            }.padding(.horizontal, 20).padding(.bottom, 8)
            #endif
            #if os(macOS)
            Text("\(inferenceLocation) · Wendy skills and MCP tools")
                .font(.caption).foregroundStyle(.secondary).frame(maxWidth: .infinity, alignment: .leading).padding(.horizontal, 28)
            if chat.loading { ProgressView("Finding models").padding() }
            #endif
            ScrollViewReader { proxy in
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 22) {
                        if chat.messages.isEmpty {
                            VStack(alignment: .leading, spacing: 12) {
                                #if os(iOS)
                                Text("Ask about your device").font(.headline)
                                if !chat.loading { Text(mobileEmptyExplanation).font(.subheadline).foregroundStyle(.secondary) }
                                #else
                                Text("How can I help with \(deviceName)?").font(.title3.bold())
                                Text(emptyExplanation).font(.subheadline).foregroundStyle(.secondary)
                                #endif
                                if !chat.loading && chat.model.isEmpty {
                                    Button(chat.inference == .device ? "Browse device models" : "Connect cloud provider", systemImage: chat.inference == .device ? "square.stack.3d.up" : "cloud") {
                                        if chat.inference == .device { showingLibrary = true } else { showingCloud = true }
                                    }
                                        .buttonStyle(.borderedProminent).accessibilityIdentifier("chat.browseModels")
                                }
                                if chat.inference == .device && !chat.loading && chat.model.isEmpty, let chooseAIDevice {
                                    Button("Use another AI device", action: chooseAIDevice).buttonStyle(.bordered)
                                }
                                #if !os(iOS)
                                ForEach(["Which apps are running?", "Explain recent device errors", "Show recent recordings"], id: \.self) { suggestion in
                                    Button(suggestion) { chat.prompt = suggestion }
                                        .buttonStyle(.bordered).disabled(chat.streaming)
                                }
                                #endif
                            }.padding(16)
                        }
                        ForEach(chat.messages) { message in
                            VStack(alignment: .leading, spacing: 8) {
                                Label(message.isUser ? "You" : modelName, systemImage: message.isUser ? "person.crop.circle" : "sparkles")
                                    .font(.caption.weight(.medium)).foregroundStyle(.secondary)
                                if !message.trace.isEmpty {
                                    DisclosureGroup("Device activity") { Text(message.trace).font(.caption.monospaced()).textSelection(.enabled).frame(maxWidth: .infinity, alignment: .leading) }
                                }
                                if chat.isWaiting(for: message) {
                                    #if os(iOS)
                                    ProgressView(chat.activity.isEmpty ? "Thinking…" : chat.activity)
                                        .font(.caption).foregroundStyle(.secondary)
                                        .accessibilityIdentifier("chat.actionProgress")
                                    #else
                                    ProgressView().controlSize(.small)
                                    #endif
                                }
                                else if message.isUser { Text(message.text).textSelection(.enabled).frame(maxWidth: .infinity, alignment: .leading) }
                                else { ChatMarkdown(source: message.text) }
                                #if os(iOS)
                                if !chat.isWaiting(for: message), chat.activeResponseID == message.id,
                                   chat.approval == nil, chat.streaming, !chat.activity.isEmpty {
                                    ProgressView(chat.activity).font(.caption).foregroundStyle(.secondary)
                                        .accessibilityIdentifier("chat.actionProgress")
                                }
                                #endif
                                if message.interrupted {
                                    Text("Response stopped").font(.caption).foregroundStyle(.secondary)
                                }
                                ChatDeviceCardsView(cards: message.cards, session: chat.session, deviceName: deviceName)
                            }.padding(16).background(message.isUser ? Color.accentColor.opacity(0.06) : .clear, in: RoundedRectangle(cornerRadius: 12))
                        }
                        if let pending = chat.approval {
                            ChatApprovalView(approval: pending, deviceName: deviceName) { allow in
                                actions.submit { await chat.resolve(pending, allow: allow) }
                            }
                            .disabled(chat.resolvingApproval)
                            .padding(.horizontal, 16)
                        }
                        #if os(iOS)
                        if chat.error != nil || !chat.unavailableReason.isEmpty {
                            connectionNotice.padding(.horizontal, 8)
                        }
                        #endif
                        Color.clear.frame(height: 1).id("bottom")
                    }.padding(.vertical, 20).padding(.horizontal, 12).frame(maxWidth: 900).frame(maxWidth: .infinity)
                }
                #if os(iOS)
                .scrollDismissesKeyboard(.interactively)
                .safeAreaInset(edge: .bottom, spacing: 0) { composer }
                #endif
                .onChange(of: chat.messages.last?.text) { _, _ in proxy.scrollTo("bottom", anchor: .bottom) }
                .onChange(of: chat.approval?.id) { _, id in
                    if id != nil { withAnimation { proxy.scrollTo("bottom", anchor: .bottom) } }
                }
            }
            #if os(macOS)
            if chat.error != nil || !chat.unavailableReason.isEmpty {
                connectionNotice
                    .frame(maxWidth: 900)
                    .padding(.horizontal, 20).padding(.vertical, 10)
            }
            #endif
            #if os(macOS)
            if chat.messages.isEmpty && !chat.loading && chat.error == nil && chat.unavailableReason.isEmpty {
                Text(chat.model.isEmpty ? "Choose a model to begin." : "Ask about this device, its apps, or recent logs.")
                    .font(.caption).foregroundStyle(.tertiary).padding(.horizontal, 26)
                    .frame(maxWidth: 900, alignment: .leading).padding(.bottom, 2)
            }
            #endif
            #if os(macOS)
            if chat.approval == nil && chat.streaming && !chat.activity.isEmpty {
                HStack(spacing: 10) {
                    ProgressView().controlSize(.small)
                    Text(chat.activity).font(.caption).foregroundStyle(.secondary)
                }.frame(maxWidth: .infinity, alignment: .leading)
                    .padding(12).background(PlatformColors.control, in: RoundedRectangle(cornerRadius: 12))
                    .padding(.horizontal, 20).accessibilityIdentifier("chat.actionProgress")
            }
            composer
            #endif
        }
        #if os(iOS)
        .background(Color(uiColor: .systemBackground))
        .toolbar {
            ToolbarItem(placement: .principal) { mobileSettingsMenu }
        }
        #endif
        .task { await chat.discoverIfNeeded() }
        .task(id: chat.turn) { if ownsResponse { await chat.respond() } }
        .onAppear { if ownsResponse { chat.setPresented(true) } }
        .onDisappear { if ownsResponse { chat.setPresented(false); chat.stop() } }
            .sheet(isPresented: $showingCloud) { ChatCloudSettings(chat: chat) }
            .sheet(isPresented: $showingLibrary) {
                ModelLibraryView(session: chat.session, deviceName: deviceName, port: chat.port) { model, port in chat.useModel(model, port: port) }
            }
            #if os(iOS)
            .sheet(isPresented: $showingConnection) {
                NavigationStack {
                    Form {
                        Section("Inference server") {
                            LabeledContent("Device", value: deviceName)
                            TextField("Port", text: $chat.port).keyboardType(.numberPad)
                            Button("Find models") { actions.submit { await chat.discover(); if chat.error == nil { showingConnection = false } } }
                                .disabled(chat.streaming || chat.loading || chat.portNumber == nil)
                        }
                        if !chat.model.isEmpty { Section("Model ID") { Text(chat.model).font(.caption.monospaced()).textSelection(.enabled) } }
                        Section("Where the model runs") {
                            Text("Inference runs on \(deviceName), not this iPhone. Wendy Cloud can relay the connection to that device.")
                            Text("The selected model determines its license. A locally running model is not necessarily open source.")
                                .foregroundStyle(.secondary)
                        }
                    }
                    .navigationTitle("Connection").navigationBarTitleDisplayMode(.inline)
                    .toolbar { ToolbarItem(placement: .confirmationAction) { Button("Close") { showingConnection = false } } }
                }.presentationDetents([.medium, .large]).presentationBackground(Color(uiColor: .systemGroupedBackground))
            }
            #endif
            .focusedSceneValue(\.devicePaneRefresh, PaneRefreshAction(enabled: !chat.loading && !chat.streaming, perform: { actions.submit { await chat.discover() } }))
    }

    private var composer: some View {
        VStack(spacing: 8) {
            #if os(iOS)
            if chat.messages.isEmpty && !chat.model.isEmpty {
                ScrollView(.horizontal) {
                    HStack(spacing: 8) {
                        suggestion("Running apps", prompt: "Which apps are running?", symbol: "square.grid.2x2")
                        suggestion("Recent errors", prompt: "Explain recent device errors", symbol: "exclamationmark.bubble")
                        suggestion("Recordings", prompt: "Show recent recordings", symbol: "play.rectangle")
                    }.padding(.horizontal, 2)
                }.scrollIndicators(.hidden)
            }
            #endif
            HStack(alignment: .bottom, spacing: 10) {
                TextField("Message", text: $chat.prompt, axis: .vertical)
                    .lineLimit(1...6).textFieldStyle(.plain)
                    .padding(.vertical, 9).padding(.leading, 6)
                    .frame(maxWidth: .infinity, minHeight: 36, alignment: .leading)
                    .onSubmit { chat.send() }
                Button {
                    if chat.streaming { chat.stop() } else { chat.send() }
                } label: {
                    Image(systemName: chat.streaming ? "stop.fill" : "arrow.up")
                        .font(.system(size: 15, weight: .semibold))
                        .foregroundStyle(chat.streaming || chat.canSend ? Color.white : Color.secondary)
                        .frame(width: 36, height: 36)
                        .background(chat.streaming || chat.canSend ? Color.accentColor : Color.secondary.opacity(0.12), in: Circle())
                        .contentShape(Circle())
                }
                .buttonStyle(.plain).disabled(!chat.streaming && !chat.canSend)
                .help(chat.streaming ? "Stop response" : "Send message")
                .accessibilityLabel(chat.streaming ? "Stop response" : "Send message")
            }
            .padding(8)
            #if os(iOS)
            .chatInputBackground()
            #else
            .background(PlatformColors.control, in: RoundedRectangle(cornerRadius: 18))
            .overlay(RoundedRectangle(cornerRadius: 18).strokeBorder(PlatformColors.separator.opacity(0.5)))
            #endif
        }.frame(maxWidth: 900).padding(.horizontal, 16).padding(.bottom, 10).padding(.top, 6)
    }

    #if os(iOS)
    private func suggestion(_ title: String, prompt: String, symbol: String) -> some View {
        Button { chat.prompt = prompt } label: {
            Label(title, systemImage: symbol)
                .font(.caption.weight(.medium)).foregroundStyle(.secondary)
                .padding(.horizontal, 12).frame(minHeight: 36)
                .background(.regularMaterial, in: Capsule())
                .contentShape(Capsule())
        }.buttonStyle(.plain).disabled(chat.streaming)
    }

    private var mobileSettingsMenu: some View {
        Menu {
            Section(deviceName) {
                Picker("Run model", selection: Binding(get: { chat.inference }, set: { source in
                    chat.selectInference(source)
                    if source == .cloud { showingCloud = true }
                    else { actions.submit { await chat.discover() } }
                })) {
                    ForEach(ChatInference.allCases, id: \.self) { Text($0.title).tag($0) }
                }.pickerStyle(.inline).accessibilityIdentifier("chat.inference")
                Picker("Model", selection: $chat.model) {
                    Text("Choose a model").tag("")
                    ForEach(chat.models) { Text($0.displayName).tag($0.id) }
                }
            }
            Section {
                if chat.inference == .device {
                    Button("Browse models", systemImage: "square.stack.3d.up") { showingLibrary = true }
                    Button("Connection settings", systemImage: "network") { showingConnection = true }
                } else {
                    Button("Cloud models & API key", systemImage: "cloud") { showingCloud = true }
                }
                Button("Refresh models", systemImage: "arrow.clockwise") { actions.submit { await chat.discover() } }
                if let chooseAIDevice {
                    Button("Change device", systemImage: "cpu", action: chooseAIDevice)
                }
            }
            if !chat.messages.isEmpty {
                Section { Button("New chat", systemImage: "square.and.pencil") { chat.clear() } }
            }
        } label: {
            HStack(spacing: 6) {
                Text(chat.loading ? "Finding models…" : chat.model.isEmpty ? "Ask Wendy" : modelName)
                    .font(.headline).lineLimit(1).truncationMode(.middle)
                Image(systemName: "chevron.down").font(.caption2.weight(.semibold))
            }.foregroundStyle(.primary).frame(minHeight: 44).contentShape(Rectangle())
        }.disabled(chat.streaming || chat.loading)
            .accessibilityLabel("Chat settings")
            .accessibilityValue(chat.model.isEmpty ? "No model selected" : modelName)
            .accessibilityIdentifier("chat.settings")
    }

    private var mobileEmptyExplanation: String {
        if chat.inference == .cloud && !chat.hasCloudKey { return "Connect a cloud provider to start a conversation." }
        if chat.model.isEmpty { return "Choose a model from this device or a cloud provider." }
        return "Ask about apps, logs, or recordings. Device changes need your confirmation."
    }
    #endif

    private var inferenceLocation: String {
        chat.inference == .device ? "Runs on \(deviceName)" : "Runs in \(chat.cloudProvider.title) cloud · Device: \(deviceName)"
    }
    private var emptyExplanation: String {
        if chat.loading { return "Finding available models…" }
        if chat.inference == .cloud {
            if !chat.hasCloudKey { return "Connect your provider with your own API key. No model needs to be installed on \(deviceName)." }
            if chat.error != nil { return "The cloud provider could not be reached. Check your API key, account access and connection." }
            if chat.model.isEmpty { return "Choose an available model in Cloud models." }
            return "Messages and requested device context are sent to \(chat.cloudProvider.title). API usage is billed by your provider. Device changes need your confirmation."
        }
        if chat.error != nil { return "Wendy could not check the device model server. Review the connection below, or choose Cloud." }
        if chat.model.isEmpty { return "Download and run a model on \(deviceName), or choose Cloud to use your own provider API key." }
        return "Device changes need your confirmation."
    }
    private var connectionNotice: some View {
        let unavailable = !chat.unavailableReason.isEmpty
        let title = unavailable ? "Model server unavailable" : chat.messages.isEmpty ? "Could not load models" : "Chat request failed"
        return HStack(alignment: .top, spacing: 12) {
            Image(systemName: "exclamationmark.triangle.fill")
                .font(.title3).foregroundStyle(.orange).accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 8) {
                Text(title).font(.headline)
                Text(unavailable
                     ? "\(modelName) is downloaded on \(deviceName), but Wendy could not reach its server. Check that the model app is running, then retry."
                     : chat.inference == .cloud
                     ? "Check your API key, account credits, and internet connection."
                     : "The request could not finish. Check the connection to \(deviceName) and try again. Your conversation is still here.")
                    .font(.callout).fixedSize(horizontal: false, vertical: true)
                HStack(spacing: 12) {
                    Button(chat.loading ? "Checking…" : "Retry connection") { actions.submit { await chat.discover() } }
                        .buttonStyle(.bordered).disabled(chat.loading || chat.streaming)
                    Button(chat.inference == .device ? "Connection settings" : "Cloud settings") {
                        if chat.inference == .device { showingConnection = true } else { showingCloud = true }
                    }
                        .buttonStyle(.borderless).disabled(chat.streaming)
                }
                Button("Technical details") { showingConnectionDetails = true }
                    .font(.callout)
            }.frame(maxWidth: .infinity, alignment: .leading)
        }
        .padding(16)
        .background(Color.orange.opacity(0.10), in: RoundedRectangle(cornerRadius: 12))
        .overlay(RoundedRectangle(cornerRadius: 12).strokeBorder(Color.orange.opacity(0.4)))
        .accessibilityElement(children: .contain)
    }

}

// Block layout stays native SwiftUI; Foundation parses inline emphasis, code,
// and links. Fenced code remains literal, including during partial streaming.
struct ChatMarkdownBlock: Equatable {
    enum Kind: Equatable { case paragraph, heading(Int), item(String, Int), code, quote, rule, table }
    let kind: Kind
    let text: String

    static func parse(_ source: String) -> [Self] {
        let lines = source.components(separatedBy: "\n")
        var blocks: [Self] = []
        var paragraph: [String] = []
        var index = 0
        func flush() {
            if !paragraph.isEmpty { blocks.append(Self(kind: .paragraph, text: paragraph.joined(separator: "\n"))); paragraph = [] }
        }
        while index < lines.count {
            let line = lines[index]
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            index += 1
            if trimmed.isEmpty { flush(); continue }
            if trimmed.hasPrefix("```") || trimmed.hasPrefix("~~~") {
                flush()
                let fence = String(trimmed.prefix(while: { $0 == trimmed.first! }))
                var code: [String] = []
                while index < lines.count {
                    let next = lines[index]; index += 1
                    if next.trimmingCharacters(in: .whitespaces).hasPrefix(fence) { break }
                    code.append(next)
                }
                blocks.append(Self(kind: .code, text: code.joined(separator: "\n")))
                continue
            }
            let heading = trimmed.prefix(while: { $0 == "#" }).count
            if (1...6).contains(heading), trimmed.dropFirst(heading).first == " " {
                flush(); blocks.append(Self(kind: .heading(heading), text: String(trimmed.dropFirst(heading + 1)))); continue
            }
            if ["---", "***", "___"].contains(trimmed) { flush(); blocks.append(Self(kind: .rule, text: "")); continue }
            if trimmed.hasPrefix(">") {
                flush(); blocks.append(Self(kind: .quote, text: String(trimmed.dropFirst()).trimmingCharacters(in: .whitespaces))); continue
            }
            if index < lines.count, trimmed.contains("|"), isTableDivider(lines[index]) {
                flush(); index += 1
                var rows = [trimmed]
                while index < lines.count, lines[index].contains("|"), !lines[index].trimmingCharacters(in: .whitespaces).isEmpty {
                    rows.append(lines[index]); index += 1
                }
                blocks.append(Self(kind: .table, text: rows.joined(separator: "\n"))); continue
            }
            var marker: String?
            var body = ""
            if ["- ", "* ", "+ "].contains(where: { trimmed.hasPrefix($0) }) {
                marker = "•"; body = String(trimmed.dropFirst(2))
                if body.hasPrefix("[ ] ") { marker = "☐"; body = String(body.dropFirst(4)) }
                else if body.lowercased().hasPrefix("[x] ") { marker = "☑"; body = String(body.dropFirst(4)) }
            } else {
                let digits = trimmed.prefix(while: { $0.isNumber })
                let rest = trimmed.dropFirst(digits.count)
                if !digits.isEmpty, rest.hasPrefix(". ") || rest.hasPrefix(") ") {
                    marker = String(digits) + "."; body = String(rest.dropFirst(2))
                }
            }
            if let marker {
                flush()
                blocks.append(Self(kind: .item(marker, min(6, (line.count - trimmed.count) / 2)), text: body))
            } else { paragraph.append(line) }
        }
        flush()
        return blocks
    }

    static func tableCells(_ row: String) -> [String] {
        var text = row.trimmingCharacters(in: .whitespaces)
        if text.hasPrefix("|") { text.removeFirst() }
        if text.hasSuffix("|") { text.removeLast() }
        return text.components(separatedBy: "|").map { $0.trimmingCharacters(in: .whitespaces) }
    }
    private static func isTableDivider(_ row: String) -> Bool {
        let cells = tableCells(row)
        return !cells.isEmpty && cells.allSatisfy { cell in
            let dashes = cell.trimmingCharacters(in: CharacterSet(charactersIn: ":"))
            return dashes.count >= 3 && dashes.allSatisfy { $0 == "-" }
        }
    }
}

struct ChatMarkdown: View {
    let source: String
    private func inline(_ text: String) -> Text {
        Text((try? AttributedString(markdown: text, options: .init(interpretedSyntax: .inlineOnlyPreservingWhitespace))) ?? AttributedString(text))
    }
    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            ForEach(Array(ChatMarkdownBlock.parse(source).enumerated()), id: \.offset) { _, block in
                switch block.kind {
                case .paragraph:
                    inline(block.text).fixedSize(horizontal: false, vertical: true)
                case .heading(let level):
                    inline(block.text).font(level <= 2 ? .title3 : .headline).fontWeight(.semibold).padding(.top, 4)
                case .item(let marker, let depth):
                    HStack(alignment: .firstTextBaseline, spacing: 8) {
                        Text(marker).monospacedDigit().frame(minWidth: 16, alignment: .trailing)
                        inline(block.text).fixedSize(horizontal: false, vertical: true)
                    }.padding(.leading, CGFloat(depth) * 16)
                case .code:
                    ScrollView(.horizontal) {
                        Text(block.text).font(.system(.callout, design: .monospaced)).fixedSize(horizontal: true, vertical: true).padding(10)
                    }.background(Color.primary.opacity(0.045), in: RoundedRectangle(cornerRadius: 6))
                case .quote:
                    HStack(alignment: .top, spacing: 10) {
                        Rectangle().fill(.tertiary).frame(width: 3)
                        inline(block.text).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                    }.fixedSize(horizontal: false, vertical: true)
                case .rule: Divider()
                case .table:
                    let rows = block.text.components(separatedBy: "\n").map(ChatMarkdownBlock.tableCells)
                    ScrollView(.horizontal) {
                        Grid(alignment: .leading, horizontalSpacing: 18, verticalSpacing: 8) {
                            ForEach(Array(rows.enumerated()), id: \.offset) { index, row in
                                GridRow {
                                    ForEach(Array(row.enumerated()), id: \.offset) { _, cell in
                                        inline(cell).fontWeight(index == 0 ? .semibold : .regular)
                                    }
                                }
                                if index == 0 { Divider().gridCellUnsizedAxes(.horizontal) }
                            }
                        }.padding(10)
                    }.background(Color.primary.opacity(0.035), in: RoundedRectangle(cornerRadius: 6))
                }
            }
        }
        .textSelection(.enabled)
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

#if os(iOS)
private extension View {
    @ViewBuilder func chatInputBackground() -> some View {
        let shape = RoundedRectangle(cornerRadius: 24)
        if #available(iOS 26, *) {
            glassEffect(.regular, in: shape)
        } else {
            background(.regularMaterial, in: shape)
        }
    }
}
#endif
