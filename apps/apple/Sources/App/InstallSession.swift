#if os(macOS)
    import SwiftUI
    import WendyHost

    @MainActor
    final class InstallSession: ObservableObject {
        static let shared = InstallSession()
        enum Step: Int, CaseIterable {
            case choose, prepare, configure, review, progress, boot
            var title: String {
                switch self {
                case .choose: "Device"
                case .prepare: "Preparation"
                case .configure: "Settings"
                case .review: "Review"
                case .progress: "Installation"
                case .boot: "First boot"
                }
            }
        }
        @Published var step = Step.choose
        @Published var board: InstallBoard = .pi5 { didSet { invalidateVerification() } }
        @Published var method: InstallMethod = .sd {
            didSet { acceptOpenAccess = false }
        }
        @Published var acceptOpenAccess = false
        var accessReady: Bool { method == .serial || acceptOpenAccess }
        @Published var running = false
        @Published var installed = false
        @Published private(set) var verified = false
        @Published private(set) var verifying = false
        @Published private(set) var verificationError: String?

        private func invalidateVerification() {
            verified = false
            verificationError = nil
        }
        @Published var error: String?
        @Published var address = "" { didSet { invalidateVerification() } }
        @Published var version = "" { didSet { invalidateVerification() } }
        @Published var requireEnrollment = false { didSet { invalidateVerification() } }
        var guide: InstallGuide { InstallGuide(board: board, method: method) }
        var menuTitle: String { running ? "Show running installer" : "Install or verify Wendy" }
        @Published var target = "" {
            didSet { acceptOpenAccess = false }
        }
        @Published var name = ""
        @Published var ssid = "" {
            didSet {
                guard ssid != oldValue else { return }
                acceptOpenAccess = false
                openNetwork = false
                password = ""
            }
        }
        @Published var openNetwork = false {
            didSet {
                if openNetwork { password = "" }
            }
        }
        var wifiReady: Bool {
            if ssid.isEmpty { return true }
            guard !ssid.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return false }
            return openNetwork || !password.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        }
        var wifiSummary: String {
            if ssid.isEmpty { return "Skip" }
            return ssid + (openNetwork ? " · Open network" : " · Password protected")
        }
        @Published var password = ""
        @Published var confirmation = ""
        @Published var answer = ""
        @Published private(set) var history: [HardwareInstaller.Snapshot] = []
        @Published private(set) var usbVerified = false
        @Published var answers: [String: String] = [:]
        @Published var choices: HardwareInstaller.Snapshot?
        @Published var question: HardwareInstaller.Snapshot?
        @Published var plan: HardwareInstaller.Snapshot?
        @Published var detail = ""
        @Published var stopping = false
        var needsTarget: Bool { method.isMedia || method == .serial }
        var request: HardwareInstaller.Request {
            var r = HardwareInstaller.Request(board: board.rawValue, method: method.rawValue)
            r.target = target
            r.version = question?.version ?? version.trimmingCharacters(in: .whitespacesAndNewlines)
            r.name = name
            r.ssid = ssid
            r.acceptOpenAccess = acceptOpenAccess
            r.openNetwork = !ssid.isEmpty && openNetwork
            r.password = ssid.isEmpty || openNetwork ? "" : password
            r.answers = answers
            return r
        }

        func select(_ board: InstallBoard) {
            guard !running else { return }
            reset()
            self.board = board
            method = board.methods[0]
        }

        func discard() {
            guard !running else { return }
            if let plan { HardwareInstaller.discard(ticket: plan.ticket) }
            plan = nil
            acceptOpenAccess = false
            confirmation = ""
        }

        func reset() {
            guard !running else { return }
            discard()
            installed = false
            usbVerified = false
            stopping = false
            step = .choose
            address = ""
            version = ""
            requireEnrollment = false
            name = ""
            ssid = ""
            openNetwork = false
            password = ""
            target = ""
            choices = nil
            clearProfile()
        }

        func clearProfile() {
            history = []
            answers = [:]
            answer = ""
            question = nil
            error = nil
        }

        func backFromSettings() {
            guard step == .configure else { return }
            error = nil
            if let previous = history.popLast() {
                answer = answers.removeValue(forKey: previous.question) ?? ""
                question = previous
            } else if question != nil {
                clearProfile()
            } else {
                acceptOpenAccess = false
                step = .prepare
            }
        }

        func refresh() async throws {
            choices = nil
            target = ""
            guard needsTarget else { return }
            let result = try await HardwareInstaller.targets(serial: method == .serial)
            try Task.checkCancellation()
            choices = result
        }

        func next() async throws {
            guard step == .configure, wifiReady, accessReady else { return }
            if method == .serial && question?.question.isEmpty != true {
                var r = HardwareInstaller.Request(board: board.rawValue, method: method.rawValue)
                r.answers = answers
                r.version =
                    question?.version ?? version.trimmingCharacters(in: .whitespacesAndNewlines)
                if let question {
                    guard question.options.isEmpty || question.options.contains(answer) else {
                        return
                    }
                    r.answers[question.question] = answer
                }
                let result = try await HardwareInstaller.nextQuestion(r)
                try Task.checkCancellation()
                answers = r.answers
                if let question { history.append(question) }
                question = result
                answer =
                    result.options.isEmpty || result.options.contains(result.suggestion)
                    ? result.suggestion : ""
                return
            }
            let result = try await HardwareInstaller.review(request)
            if Task.isCancelled {
                HardwareInstaller.discard(ticket: result.ticket)
                return
            }
            plan = result
            confirmation = ""
            step = .review
        }

        func start() {
            guard !running, step == .review, let plan, confirmation == "ERASE" else { return }
            do {
                try HardwareInstaller.start(ticket: plan.ticket, confirmation: confirmation)
                version = plan.version
                password = ""
                confirmation = ""
                running = true
                detail = "Checking the selected device…"
                step = .progress
            } catch { self.error = error.localizedDescription }
        }

        func monitor() async {
            guard step == .progress, let plan else { return }
            while !Task.isCancelled {
                do {
                    let status = try HardwareInstaller.status(ticket: plan.ticket)
                    detail = status.detail
                    if status.running {
                        try await Task.sleep(for: .milliseconds(250))
                        continue
                    }
                    usbVerified = status.verifiesStartup
                    installed = true
                    step = .boot
                } catch is CancellationError { return } catch {
                    self.error = error.localizedDescription
                }
                running = false
                discard()
                return
            }
        }

        struct BootRequest: Equatable {
            let address: String
            let deviceType: String?
            let version: String?
            let requireEnrollment: Bool
        }

        var bootRequest: BootRequest? {
            let host = address.trimmingCharacters(in: .whitespacesAndNewlines)
            let release = version.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !host.isEmpty, board == .other || !release.isEmpty else { return nil }
            return BootRequest(
                address: host,
                deviceType: board == .other ? nil : board.rawValue,
                version: board == .other ? nil : release,
                requireEnrollment: requireEnrollment
            )
        }

        func verify(
            using check: (BootRequest) async throws -> Void = { request in
                try await GoClient.shared.verifyFirstBoot(
                    at: request.address,
                    deviceType: request.deviceType,
                    osVersion: request.version,
                    requireEnrollment: request.requireEnrollment
                )
            }
        ) async {
            guard !running, let request = bootRequest else { return }
            invalidateVerification()
            verifying = true
            running = true
            defer {
                verifying = false
                running = false
            }
            do {
                try await check(request)
                guard request == bootRequest, !Task.isCancelled else { return }
                verified = true
            } catch {
                guard request == bootRequest, !Task.isCancelled else { return }
                verificationError = error.localizedDescription
            }
        }

    }
#endif
