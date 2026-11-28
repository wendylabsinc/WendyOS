import SwiftUI

@MainActor
final class SiteRobotTelemetry: ObservableObject {
    @Published var reading: SiteRobotReading?
}

struct SiteRobotRenderHost<Content: View>: View {
    @ObservedObject var model: SiteRobotMapModel
    @ObservedObject private var telemetry: SiteRobotTelemetry
    private let content: (SiteRobotRenderState) -> Content

    init(model: SiteRobotMapModel, @ViewBuilder content: @escaping (SiteRobotRenderState) -> Content) {
        self.model = model
        self.telemetry = model.telemetry
        self.content = content
    }

    var body: some View { content(model.render) }
}

struct SiteRobotCameraHost: View {
    @ObservedObject var model: SiteRobotMapModel
    let height: CGFloat
    var body: some View {
        if !model.serial.isEmpty {
            SiteRobotCameraView(handle: model.handle, onFrame: model.acceptCameraFrame, onDecoder: model.acceptCameraDecoder).frame(height: height)
        }
    }
}

@MainActor
final class SiteRobotMapModel: ObservableObject {
    private let observationClient: any SiteRobotObserving
    private let turningClient: any SiteRobotTurning
    private let searchClient: any SiteRobotSearching

    init(observationClient: any SiteRobotObserving = SiteRobotClient.shared,
         turningClient: any SiteRobotTurning = SiteRobotClient.shared,
         searchClient: any SiteRobotSearching = SiteRobotClient.shared,
         visualMatcher: any RobotVisualMatching = RobotVisualLocalization()) {
        self.observationClient = observationClient
        self.turningClient = turningClient
        self.searchClient = searchClient
        self.visual = visualMatcher
    }

    @Published var robots: [UnitreeRobot] = []
    @Published var serial = ""
    @Published private(set) var reading: SiteRobotReading?
    let telemetry = SiteRobotTelemetry()
    @Published var error: String?
    @Published var connecting = false
    @Published var reconnectGeneration = 0
    @Published var candidates: [SiteRobotCandidate] = []
    @Published var candidateIndex = 0
    @Published var localizing = false
    @Published var fusionReport: RobotFusionReport?
    @Published var showScan = false
    @Published var showObstacles = true
    @Published var visualStatus = "Waiting for a fresh Go2 camera frame."
    @Published var referenceCount = 0
    private var cameraFrame: CameraCalibrationFrame?
    private var stationarySince = Date.distantPast
    private var hasLocalizationVideo: Bool {
        cameraDecoder?.calibrationFrames.bufferedSequence != nil || cameraFrame?.isFresh(at: .now) == true
    }
    @Published private(set) var cameraDecoder: H264AnnexBDecoder?
    @Published private(set) var lensCalibrating = false
    @Published var showLensCalibration = false
    @Published private(set) var showRotationPrompt = false
    private var rotationOffer = RobotRotationOffer()
    private var positionSearch = RobotPositionSearch()
    @Published private(set) var searchConclusion: String?
    @Published private(set) var searchTurns = 0
    @Published private(set) var searchMoves = 0
    @Published var exploreDuringSearch = true
    @Published private(set) var rotationState: RobotRotationState = .idle
    private var rotationStartPending = false
    @Published private(set) var lensSelection: RobotLensSelection?
    private var lensSession: RobotLensSession?
    private let visual: any RobotVisualMatching
    private var savedMap: RobotSavedMap?
    private var siteRevision = UUID()
    private var lastEvidence: UInt64 = 0
    private var suggestionFreshness: RobotSuggestionFreshness?
    private var matchSequence: UInt64 = 0
    private var geometryURL: URL?
    private var geometryScale = 1.0
    private var explorationEpoch = UUID()
    private var lastReadingAt = Date.distantPast
    private var lastPosition: SitePoint?
    private var lastYaw = 0.0
    @Published var selected = true
    @Published var placing = false
    @Published var anchor: SitePoint?
    @Published var destination: SitePoint?
    @Published private(set) var handle: UInt64 = 0
    private var passiveLocalization = RobotPassiveLocalization()
    private var positioningEnabled = true
    private var reconnectWithoutMotion = false
    private var remoteSearching = false
    private var remoteSearchSequence: UInt64 = 0
    private var frame = ""
    private var generation = 0
    private var actionGeneration: UInt64 = 0
    private var automaticAttempts = 0
    private var nextAutomaticAttempt = Date.distantPast
    private var automaticPaused = false
    private var awaitingLook = false
    private var rematchAfterLook = false
    let actions = AsyncActions()

    var statusLabel: String {
        if connecting { return "Connecting…" }
        if reading?.disconnected == true || (handle == 0 && error != nil) { return "Go2 disconnected" }
        if lensCalibrating { return "Measuring camera lens…" }
        if searchConclusion != nil { return "Search finished without a match" }
        if let title = rotationState.title { return title }
        if reading?.moving == true {
            return reading?.message == "Route changed to avoid a blocked area." ? "Moving along an alternative route" : "Moving"
        }
        if passiveLocalization.active && candidates.isEmpty && reading?.aligned != true { return "Waiting for a position match" }
        if localizing { return searchTurns > 0 ? "Matching view after turn \(searchTurns) of 6…" : "Locating Go2…" }
        if !candidates.isEmpty { return "Confirm suggested position" }
        if reading?.ready == true {
            return reading?.usingArrivalTiming == true ? "Ready · supervised timing" : "Ready for orders"
        }
        if reading?.pose == true, reading?.aligned != true {
            return reading?.scanReady == true ? "Position not confirmed" : "Waiting for room landmarks"
        }
        return reading?.pose == true ? "Live pose · navigation unavailable" : "Waiting for Go2 position data"
    }

    func statusMessage(showsDetails: Bool) -> String? {
        guard rotationState == .idle,
              showsDetails || reading?.pose == false || reading?.disconnected == true,
              let message = reading?.message, !message.isEmpty,
              message != "Live LiDAR and odometry.", message != "Route ready", message != statusLabel else { return nil }
        return message
    }

    func setArrivalTiming(_ enabled: Bool) {
        guard handle != 0 else { return }
        actionGeneration += 1
        destination = nil
        candidates = []; localizing = false
        let request = actionGeneration, h = handle, epoch = generation
        actions.submit {
            guard request == self.actionGeneration, epoch == self.generation else { return }
            do {
                try await SiteRobotClient.shared.arrivalTiming(h, sequence: request, enabled: enabled)
                if request == self.actionGeneration, epoch == self.generation { self.error = nil; self.scheduleAutomaticLocalization() }
            } catch { if epoch == self.generation { self.error = error.localizedDescription } }
        }
    }

    func setUnderBodyAllowance(_ enabled: Bool) {
        guard handle != 0 else { return }
        actionGeneration += 1
        destination = nil; candidates = []; localizing = false
        let request = actionGeneration, h = handle, epoch = generation
        actions.submit {
            guard request == self.actionGeneration, epoch == self.generation else { return }
            do {
                try await SiteRobotClient.shared.underBodyAllowance(h, sequence: request, enabled: enabled)
                if request == self.actionGeneration, epoch == self.generation { self.error = nil; self.scheduleAutomaticLocalization() }
            } catch { if epoch == self.generation { self.error = error.localizedDescription } }
        }
    }

    func setAllowUnobservedFloor(_ enabled: Bool) {
        guard handle != 0 else { return }
        actionGeneration += 1
        destination = nil; candidates = []; localizing = false
        let request = actionGeneration, h = handle, epoch = generation
        actions.submit {
            guard request == self.actionGeneration, epoch == self.generation else { return }
            do {
                try await SiteRobotClient.shared.allowUnobservedFloor(h, sequence: request, enabled: enabled)
                if request == self.actionGeneration, epoch == self.generation { self.error = nil; self.scheduleAutomaticLocalization() }
            } catch { if epoch == self.generation { self.error = error.localizedDescription } }
        }
    }

    // A best-fit hypothesis can exist without a usable candidate. Only show
    // confirmed alignment or an explicit, labeled candidate preview.
    var canShowScanFit: Bool {
        guard telemetry.reading?.pose == true, telemetry.reading?.disconnected != true,
              !placing, (fusionReport?.tracking.selected ?? -1) >= 0 else { return false }
        return candidates.indices.contains(candidateIndex) || (candidates.isEmpty && telemetry.reading?.aligned == true)
    }

    var render: SiteRobotRenderState {
        let reading = telemetry.reading
        let live = reading?.pose == true && reading?.aligned == true
        let candidate = candidates.indices.contains(candidateIndex) ? candidates[candidateIndex] : nil
        let position = placing ? anchor : candidate?.position ?? lastPosition
        return SiteRobotRenderState(explorationEpoch: explorationEpoch, receivedAt: lastReadingAt, position: position,
            yaw: candidate?.yaw ?? lastYaw, joints: reading?.joints ?? [], selected: selected,
            fresh: live && candidate == nil, moving: reading?.moving == true, route: reading?.route ?? [], destination: destination, placing: placing, scan: showScan && canShowScanFit ? fusionReport?.overlay ?? [] : [],
            scanIsProvisional: showScan && canShowScanFit && candidate != nil,
            hazards: showObstacles && live && !placing && candidate == nil && reading?.hazardsReady == true ? reading?.hazards ?? [] : [])
    }
    func load(session: UInt64) async {
        guard session != 0 else { robots = []; serial = ""; return }
        do {
            let result = try await UnitreeClient.shared.robots(session: session)
            guard !Task.isCancelled else { return }
            robots = result.robots.filter(\.paired)
            if !robots.contains(where: { $0.serial == serial }) { serial = robots.first?.serial ?? "" }
        } catch { if !Task.isCancelled { self.error = error.localizedDescription } }
    }
    func observe(session: UInt64, site: Site, modelURL: URL, active: Bool) async {
        // Replace the whole handle so camera, alignment and pending actions all
        // belong to the new subscription. Recovery never repeats a motion order.
        for attempt in 0...3 {
            if attempt > 0 {
                do { try await Task.sleep(for: .seconds(1 << (attempt - 1))) }
                catch { return }
            }
            guard !Task.isCancelled else { return }
            let retry = await observeConnection(session: session, site: site, modelURL: modelURL,
                active: active, recovering: attempt > 0)
            guard retry, !Task.isCancelled else { return }
        }
    }

    private func observeConnection(session: UInt64, site: Site, modelURL: URL, active: Bool, recovering: Bool) async -> Bool {
        generation += 1
        explorationEpoch = UUID()
        let epoch = generation
        telemetry.reading = nil; reading = nil; anchor = nil; lastPosition = nil; lastYaw = 0; destination = nil; placing = false; error = nil
        handle = 0; connecting = false; remoteSearching = false; passiveLocalization.cancel()
        searchConclusion = nil; searchTurns = 0; searchMoves = 0
        rotationState = .idle; rotationStartPending = false
        showRotationPrompt = false; rotationOffer = RobotRotationOffer()
        cameraDecoder?.calibrationFrames.setEnabled(false)
        lensSession = nil; lensCalibrating = false; lensSelection = nil; awaitingLook = false; rematchAfterLook = false; positionSearch.cancel(); showLensCalibration = false
        candidates = []; localizing = false; candidateIndex = 0
        suggestionFreshness = nil
        geometryURL = modelURL; geometryScale = site.metresPerModelUnit
        siteRevision = site.modelRevision; fusionReport = nil; savedMap = nil; cameraFrame = nil; cameraDecoder = nil; referenceCount = 0; lastEvidence = 0
        scheduleAutomaticLocalization()
        // Reconnect telemetry without restarting a search or movement interrupted
        // by the lost connection. The user can explicitly locate again.
        if recovering || reconnectWithoutMotion {
            automaticPaused = true
            reconnectWithoutMotion = false
            if positioningEnabled { passiveLocalization.start() }
        }
        frame = "\(site.id.uuidString)/\(site.modelRevision.uuidString)"
        guard active, session != 0, !serial.isEmpty else { return false }
        connecting = true
        var owned: UInt64 = 0
        var retry = false
        do {
            owned = try await observationClient.open(session: session, serial: serial)
            guard !Task.isCancelled, epoch == generation else {
                await observationClient.close(owned); return false
            }
            handle = owned; connecting = false
            // A progress response can take longer than the operator lease on a cloud link.
            // Keep foreground telemetry polling independently until either stream ends.
            let connection = owned
            retry = try await withThrowingTaskGroup(of: Bool.self) { group in
                group.addTask { try await self.observeTelemetry(connection, epoch: epoch) }
                group.addTask { try await self.observeSearchProgress(connection, epoch: epoch) }
                defer { group.cancelAll() }
                return try await group.next() ?? false
            }
        } catch {
            if epoch == generation, !Task.isCancelled {
                self.error = error.localizedDescription
                retry = owned != 0 || recovering
            }
        }
        if owned != 0 { await observationClient.close(owned) }
        if epoch == generation {
            handle = 0; connecting = false; telemetry.reading = nil; reading = nil; showRotationPrompt = false
            remoteSearching = false; localizing = false
            positionSearch.cancel(); awaitingLook = false; rematchAfterLook = false
            candidates = []; localizing = false; destination = nil; fusionReport = nil
            rotationState = .idle; rotationStartPending = false
        }
        return retry && epoch == generation && !Task.isCancelled
    }
    private func observeTelemetry(_ owned: UInt64, epoch: Int) async throws -> Bool {
        while epoch == generation && !Task.isCancelled {
            let result = try await observationClient.poll(owned)
            guard epoch == generation, !Task.isCancelled else { break }
            accept(result)
            if result.disconnected {
                actionGeneration += 1
                error = result.message
                return true
            }
            try await Task.sleep(for: .milliseconds(100))
        }
        return false
    }

    private func observeSearchProgress(_ owned: UInt64, epoch: Int) async throws -> Bool {
        while epoch == generation && !Task.isCancelled {
            if remoteSearching {
                let searchSequence = remoteSearchSequence
                guard searchSequence == actionGeneration else {
                    remoteSearching = false
                    continue
                }
                let progress: SiteRobotClient.RemoteReply
                do {
                    progress = try await searchClient.searchStatus(owned)
                } catch {
                    guard remoteSearching, searchSequence == actionGeneration else { continue }
                    throw error
                }
                guard epoch == generation, !Task.isCancelled else { break }
                guard remoteSearching, searchSequence == remoteSearchSequence, searchSequence == actionGeneration else { continue }
                searchTurns = progress.SearchTurns
                searchMoves = progress.SearchMoves ?? 0
                if let report = progress.Fusion { fusionReport = report }
                if progress.SearchState == "searching" {
                    switch progress.SearchPhase {
                    case "waiting": rotationState = .waitingForClearView(progress.SearchMessage)
                    case "turning": rotationState = .turning(max(1, searchTurns))
                    case "matching": rotationState = .matching(searchTurns)
                    case "advancing": rotationState = .advancing(searchMoves)
                    case "settling": rotationState = .settling(searchMoves)
                    default: rotationState = telemetry.reading?.moving == true ? .turning(searchTurns) : .matching(searchTurns)
                    }
                } else {
                    remoteSearching = false; positionSearch.cancel(); localizing = false
                    if let report = progress.Fusion, progress.SearchState == "complete" {
                        fusionReport = report
                        candidates = (report.candidates ?? []).map { SiteRobotCandidate(position: SitePoint(x: $0.X, y: $0.FloorY, z: $0.Z), yaw: $0.Yaw, rms: $0.RMS, coverage: $0.Coverage) }
                        matchSequence = remoteSearchSequence; candidateIndex = 0
                        error = nil
                        suggestionFreshness = RobotSuggestionFreshness(observationRevision: report.observationRevision, received: .now)
                        rotationState = .idle
                        confirmAutomaticPosition(report)
                    } else {
                        let reason = Self.searchFailureMessage(progress.SearchMessage)
                        error = reason; rotationState = .stopped(reason)
                        passiveLocalization.start(after: telemetry.reading?.observationRevision)
                    }
                }
            }
            try await Task.sleep(for: .milliseconds(100))
        }
        return false
    }

    func accept(_ result: SiteRobotReading) {
        lastReadingAt = .now
        if result.moving || !result.pose || result.disconnected || telemetry.reading?.moving == true {
            stationarySince = lastReadingAt
        }
        if result.aligned != true && telemetry.reading?.aligned == true {
            explorationEpoch = UUID()
            lastPosition = nil
            automaticPaused = true
            if positioningEnabled { passiveLocalization.start() }
        }
        if result.pose && result.aligned {
            lastPosition = SitePoint(x: result.x, y: result.floorY, z: result.z)
            lastYaw = result.yaw
        }
        telemetry.reading = result
        if reading?.hasSameControls(as: result) != true { reading = result }
        if showRotationPrompt && (!result.pose || result.aligned || result.moving) { showRotationPrompt = false }
        let cameraSequence = cameraDecoder?.calibrationFrames.bufferedSequence ?? cameraFrame.flatMap { $0.isFresh(at: .now) ? $0.sequence : nil }
        if result.pose, result.measurementsReady, !result.disconnected, !result.moving, !result.aligned,
           !localizing, canStartRotationSearch,
           passiveLocalization.takeAttempt(revision: result.observationRevision, cameraSequence: cameraSequence) {
            locate(passiveRecovery: true)
        }
        if !automaticPaused, Date.now >= nextAutomaticAttempt, canStartRotationSearch {
            startRotationSearch()
        }
    }

    private static func searchFailureMessage(_ message: String) -> String {
        if message.isEmpty || message == "Live LiDAR and odometry." || message == "Route ready" {
            return "Discovery stopped before it completed. Matching new observations while Go2 stays still."
        }
        return message
    }

    func acceptCameraDecoder(_ decoder: H264AnnexBDecoder) {
        if cameraDecoder !== decoder {
            cameraDecoder?.calibrationFrames.setEnabled(false)
            cameraDecoder = decoder
            cameraFrame = nil
            decoder.calibrationFrames.setEnabled(lensCalibrating)
        }
    }

    func acceptCameraFrame(_ frame: CameraCalibrationFrame) {
        guard frame.isFresh(at: Date()), cameraFrame == nil || frame.received > cameraFrame!.received else { return }
        let mode = RobotCameraMode(frame)
        if cameraFrame.map({ RobotCameraMode($0) }) != mode {
            lensSelection = RobotLensSelection.resolve(mode: mode, measured: nil)
        }
        cameraFrame = frame
    }

    func beginLensCalibration() throws -> RobotLensSession {
        guard handle != 0, !serial.isEmpty, lensSession == nil else {
            throw WendyError(message: "Connect Go2 before measuring its lens.")
        }
        let search = positionSearch
        stop()
        positionSearch = search
        let token = RobotLensSession(handle: handle, robot: serial)
        lensSession = token; lensCalibrating = true
        cameraDecoder?.calibrationFrames.setEnabled(true)
        return token
    }

    func lensCalibrationFrame(_ token: RobotLensSession) throws -> CameraCalibrationFrame? {
        guard lensSession == token, handle == token.handle, serial == token.robot else {
            throw WendyError(message: "The Go2 connection changed. Close and reopen lens calibration.")
        }
        return cameraFrame
    }

    func saveMeasuredLens(_ lens: SiteCameraLens, session token: RobotLensSession, mode: RobotCameraMode) async throws {
        guard let frame = try lensCalibrationFrame(token), frame.isFresh(at: .now), RobotCameraMode(frame) == mode else {
            throw WendyError(message: "Wait for fresh frames in the same Go2 camera mode before saving calibration.")
        }
        let profile = RobotLensProfile(robot: token.robot, lens: lens, measuredAt: .now)
        try Task.checkCancellation()
        try await BlockingWork.run(on: .global(qos: .utility)) { try RobotLensStore.save(profile, mode: mode) }
        try Task.checkCancellation()
        _ = try lensCalibrationFrame(token)
        lensSelection = RobotLensSelection(lens: lens, source: .measured)
        visualStatus = "Measured Go2 lens saved. Waiting to match the room."
    }

    func endLensCalibration(_ token: RobotLensSession, completed: Bool = false) {
        guard lensSession == token else { return }
        cameraDecoder?.calibrationFrames.setEnabled(false)
        lensSession = nil; lensCalibrating = false
        if completed {
            positionSearch.resumeAfterCalibration(now: .now)
            rematchAfterLook = true
            scheduleAutomaticLocalization()
        } else { positionSearch.cancel(); automaticPaused = true }
    }

    func beginAlignment() {
        guard !lensCalibrating else { return }
        stop()
        if geometryURL?.pathExtension == "scn", let url = geometryURL,
           let bytes = try? Data(contentsOf: url.deletingLastPathComponent().appendingPathComponent("points.json")),
           let points = try? JSONDecoder().decode([SitePoint].self, from: bytes), points.isEmpty {
            actionGeneration += 1
            let request = actionGeneration, h = handle, f = frame, epoch = generation
            actions.submit {
                do {
                    try await SiteRobotClient.shared.align(h, sequence: request, frame: f, position: SitePoint(x: 0, y: 0, z: 0), yaw: 0)
                    if epoch == self.generation { self.selected = true; self.placing = false }
                } catch { if epoch == self.generation { self.error = error.localizedDescription } }
            }
            return
        }
        candidates = []
        selected = true; anchor = nil; lastPosition = nil; destination = nil; placing = true
    }
    func point(_ point: SitePoint, immediate: Bool) {
        guard selected, point.isValid, handle != 0, !lensCalibrating else { return }
        if !candidates.isEmpty { error = "Confirm the suggested Go2 position before choosing a destination."; return }
        if placing {
            guard reading?.pose == true else { error = "Wait for a live pose before aligning Go2."; return }
            guard let anchor else { self.anchor = point; return }
            guard hypot(point.x-anchor.x, point.z-anchor.z) >= 0.25 else { error = "Choose a heading point at least 25 cm ahead of Go2."; return }
            actionGeneration += 1
            let request = actionGeneration
            let h = handle, f = frame, epoch = generation
            let yaw = atan2(-(point.z-anchor.z), point.x-anchor.x)
            actions.submit {
                guard request == self.actionGeneration, epoch == self.generation else { return }
                do {
                    var geometry: SiteRobotGeometryPacket?
                    if let url = self.geometryURL, url.pathExtension != "scn" {
                        geometry = try await SiteRobotGeometry.semantic(url, scale: self.geometryScale)
                    }
                    guard request == self.actionGeneration, epoch == self.generation else { return }
                    try await SiteRobotClient.shared.align(h, sequence: request, frame: f, position: anchor, yaw: yaw, geometry: geometry)
                    guard request == self.actionGeneration, self.generation == epoch else { return }
                    self.explorationEpoch = UUID()
                    self.placing = false; self.error = nil
                } catch { if self.generation == epoch { self.error = error.localizedDescription } }
            }
            return
        }
        guard let reading, reading.aligned else { error = "Wait for a suggested Go2 position and confirm it, or place it manually."; return }
        guard abs(point.y-reading.floorY) < 0.15 else { error = "Choose a point on the same level floor as Go2."; return }
        destination = point
        command(move: immediate)
    }
    func command(move: Bool) {
        guard let destination, handle != 0, !lensCalibrating else { return }
        actionGeneration += 1
        let request = actionGeneration, h = handle, f = frame, epoch = generation
        actions.submit {
            guard request == self.actionGeneration, epoch == self.generation else { return }
            do {
                try await SiteRobotClient.shared.destination(h, sequence: request, frame: f, point: destination, move: move)
                if request == self.actionGeneration, epoch == self.generation { self.error = nil }
            } catch { if request == self.actionGeneration, epoch == self.generation { self.error = error.localizedDescription } }
        }
    }

    /// Starts a Linux find mission as this session's next order, so a later
    /// Stop or destination from this model supersedes it.
    func find(query: String, bark: Bool, model: String, port: UInt32) async throws {
        guard handle != 0, reading?.ready == true else { throw WendyError(message: "Go2 is not ready to move yet.") }
        actionGeneration += 1
        destination = nil
        try await SiteRobotClient.shared.find(handle, sequence: actionGeneration, frame: frame, query: query, bark: bark, model: model, port: port)
    }

    func stop() {
        positioningEnabled = false
        actionGeneration += 1
        remoteSearching = false; passiveLocalization.cancel()
        error = nil
        automaticPaused = true; awaitingLook = false; rematchAfterLook = false; positionSearch.cancel()
        candidates = []; localizing = false
        placing = false; destination = nil
        searchConclusion = nil; searchTurns = 0; searchMoves = 0
        rotationState = .idle; rotationStartPending = false
        dismissRotationPrompt()
        let h = handle, request = actionGeneration
        actions.submit { if h != 0 { await self.turningClient.stop(h, sequence: request) } }
    }

    private func scheduleAutomaticLocalization() {
        automaticAttempts = 0
        automaticPaused = false
        nextAutomaticAttempt = Date.now.addingTimeInterval(1)
    }

    private func waitForLocalizationMeasurements() {
        if positionSearch.active { rotationState = .waitingForMeasurements }
        error = "Waiting for fresh LiDAR and odometry. Try locating again when measurements are ready."
        scheduleAutomaticLocalization()
    }

    var isMatchingPassively: Bool { localizing && passiveLocalization.active }

    var canStartRotationSearch: Bool {
        handle != 0 && reading?.pose == true && reading?.disconnected != true && reading?.aligned != true && reading?.moving != true &&
        (!localizing || isMatchingPassively) && !remoteSearching && !lensCalibrating && !showLensCalibration &&
        !placing && candidates.isEmpty && !awaitingLook && !positionSearch.active
    }

    private func offerRotationIfNeeded(failedMatch: Bool = false) {
        let eligible = canStartRotationSearch && !automaticPaused && !positionSearch.active
        if rotationOffer.shouldPresent(eligible: eligible, scanReady: reading?.scanReady == true,
                                       failedMatch: failedMatch, now: .now) {
            startRotationSearch()
        }
    }

    func dismissRotationPrompt() {
        showRotationPrompt = false
        rotationOffer.dismiss()
    }

    var canReconnectRobot: Bool {
        !serial.isEmpty && !connecting && (handle == 0 || reading?.disconnected == true)
    }

    func reconnectRobot() {
        guard canReconnectRobot else { return }
        // Restore observations and position matching, never the old motion.
        reconnectWithoutMotion = true
        positioningEnabled = true
        automaticPaused = true; passiveLocalization.cancel()
        actionGeneration += 1
        remoteSearching = false; localizing = false; positionSearch.cancel()
        rotationState = .idle; searchConclusion = nil; error = nil
        reconnectGeneration += 1
    }

    var canRestartDiscovery: Bool {
        handle != 0 && geometryURL != nil && reading?.pose == true && reading?.disconnected != true && reading?.moving != true &&
        !lensCalibrating && !showLensCalibration
    }

    func restartDiscovery() {
        guard canRestartDiscovery else { return }
        automaticPaused = true; passiveLocalization.cancel(); remoteSearching = false
        actionGeneration += 1
        let request = actionGeneration, h = handle, epoch = generation, f = frame
        positionSearch.cancel(); candidates = []; fusionReport = nil; suggestionFreshness = nil
        placing = false; destination = nil; searchConclusion = nil; error = nil
        localizing = true; rotationState = .matching(0)
        actions.submit {
            do {
                guard epoch == self.generation, request == self.actionGeneration else { return }
                try await self.searchClient.resetLocalization(h, sequence: request, frame: f)
                guard epoch == self.generation, request == self.actionGeneration else { return }
                self.lastPosition = nil; self.anchor = nil; self.explorationEpoch = UUID()
                self.savedMap = nil; self.referenceCount = 0; self.localizing = false
                self.startRotationSearch(restarting: true)
            } catch {
                guard epoch == self.generation, request == self.actionGeneration else { return }
                self.localizing = false; self.error = error.localizedDescription
                self.rotationState = .stopped(error.localizedDescription)
            }
        }
    }

    func startRotationSearch() { startRotationSearch(restarting: false) }

    private func startRotationSearch(restarting: Bool) {
        guard restarting ? canRestartDiscovery : canStartRotationSearch, let url = geometryURL, !remoteSearching else { return }
        positioningEnabled = true
        automaticPaused = true
        dismissRotationPrompt()
        // Reserve a sequence for LiDAR and one for a camera-assisted retry.
        actionGeneration += 2
        let request = actionGeneration, h = handle, epoch = generation, f = frame, scale = geometryScale, revision = siteRevision
        let explore = exploreDuringSearch
        remoteSearchSequence = request; remoteSearching = false; localizing = true
        passiveLocalization.cancel(); error = nil
        searchConclusion = nil; searchTurns = 0; searchMoves = 0; rotationState = .matching(0)
        actions.submit {
            do {
                let mesh = try await SiteRobotGeometry.semantic(url, scale: scale)
                guard epoch == self.generation, request == self.actionGeneration else { return }
                var input = RobotFusionRequest(frame: f, architecture: mesh.architecture, furniture: mesh.furniture, reference: [], explore: explore)
                if self.hasLocalizationVideo && self.reading?.measurementsReady == true {
                    let lidar = try await self.searchClient.fuse(h, sequence: request - 1, request: input)
                    guard epoch == self.generation, request == self.actionGeneration else { return }
                    if !lidar.waitingForObservations {
                        if !(lidar.candidates ?? []).isEmpty {
                            self.localizing = false
                            self.applyLocalizationReport(lidar, sequence: request - 1)
                            return
                        }
                        input.visual = try await self.cameraHint(model: url, frame: f, revision: revision, request: request, epoch: epoch)
                    }
                }
                guard epoch == self.generation, request == self.actionGeneration else { return }
                try await self.searchClient.search(h, sequence: request, request: input)
                if epoch == self.generation, request == self.actionGeneration { self.remoteSearching = true }
            } catch {
                guard epoch == self.generation, request == self.actionGeneration else { return }
                self.remoteSearching = false; self.localizing = false
                self.error = error.localizedDescription; self.rotationState = .stopped(error.localizedDescription)
                self.passiveLocalization.start(after: self.telemetry.reading?.observationRevision)
            }
        }
    }


    func offerRotationRetry() {
        guard canStartRotationSearch else { return }
        startRotationSearch()
    }

    private func cameraHint(model url: URL, frame f: String, revision: UUID, request: UInt64, epoch: Int,
                            previous: SiteCameraLens? = nil, recalibrate: Bool = false) async throws -> RobotVisualHint? {
        try Task.checkCancellation()
        let robot = serial
        var hint: RobotVisualHint?
        let frames = cameraDecoder?.calibrationFrames
        let lease = frames?.acquire()
        defer { if let lease { frames?.release(lease) } }
        let deadline = ContinuousClock.now.advanced(by: .seconds(1))
        while frames?.bufferedSequence != nil && frames?.latest == nil && ContinuousClock.now < deadline {
            try Task.checkCancellation()
            guard request == actionGeneration, epoch == generation else { throw CancellationError() }
            try await Task.sleep(for: .milliseconds(20))
        }
        if let first = frames?.latest ?? cameraFrame, first.isFresh(at: .now), first.received >= stationarySince {
            do {
                let mode = RobotCameraMode(first)
                let profile = try await BlockingWork.run(on: .global(qos: .userInitiated)) {
                    try RobotLensStore.read(robot: robot, mode: mode)
                }
                guard request == self.actionGeneration, epoch == self.generation else { throw CancellationError() }
                let previous = previous.flatMap { mode.matches($0) ? $0 : nil }
                let selection = RobotLensSelection.resolve(mode: mode, measured: profile?.lens,
                                                           previous: previous, recalibrate: recalibrate)
                let lens = selection?.lens
                self.lensSelection = selection
                if self.positionSearch.active && selection == nil {
                    self.visualStatus = "Matching LiDAR geometry. No lens profile matches this camera mode; calibrate it to add visual measurements."
                } else {
                    try await self.visual.load(model: url, frame: f, revision: revision)
                    guard request == self.actionGeneration, epoch == self.generation else { throw CancellationError() }
                    let result = try await self.visual.locate(first: first, lens: lens) {
                        let deadline = ContinuousClock.now.advanced(by: .seconds(3))
                        while ContinuousClock.now < deadline {
                            try Task.checkCancellation()
                            guard request == self.actionGeneration, epoch == self.generation else { throw CancellationError() }
                            if let next = frames?.latest ?? self.cameraFrame, first.received >= self.stationarySince, next.sequence != first.sequence,
                               next.received.timeIntervalSince(first.received) >= 0.5, next.isFresh(at: Date()) { return next }
                            try await Task.sleep(for: .milliseconds(100))
                        }
                        throw WendyError(message: "Waiting for a second fresh camera frame.")
                    }
                    guard request == self.actionGeneration, epoch == self.generation else { throw CancellationError() }
                    guard first.received >= self.stationarySince, self.reading?.moving != true,
                          let latest = frames?.latest ?? self.cameraFrame, RobotCameraMode(latest) == mode else {
                        throw WendyError(message: "The Go2 camera mode changed while matching the room.")
                    }
                    hint = result.0
                    if result.1.measured {
                        self.lensSelection = RobotLensSelection(lens: result.1, source: .measured)
                        self.visualStatus = "Calibrated camera pose verified on two frames."
                    } else if selection?.source == .go2Preset {
                        self.visualStatus = "Go2 preset matched on two frames; used as supporting evidence."
                    } else {
                        self.lensSelection = RobotLensSelection(lens: result.1, source: .estimated)
                        self.visualStatus = "Estimated camera pose verified on two frames; used as supporting evidence."
                    }
                }
            } catch is CancellationError { throw CancellationError() }
            catch SiteLocalizationError.noSolution(let reason, let matches, let inliers) {
                let detail: String
                switch reason {
                case 1: detail = "Too few shared features were found between this view and the room references."
                case 3: detail = "Matches occupy too little of the image to verify a position."
                case 7: detail = "Matches lie on one plane, so this view cannot determine the camera lens."
                default: detail = "The matches did not pass camera geometry validation."
                }
                self.visualStatus = "Camera: \(matches) matches, \(inliers) consistent. \(detail) More room references from Go2's height are needed."
            }
            catch { self.visualStatus = "Camera: \(error.localizedDescription)" }
        } else {
            self.visualStatus = "No fresh camera reference yet. Matching measured geometry."
        }
        try Task.checkCancellation()
        guard request == actionGeneration, epoch == generation else { throw CancellationError() }
        return hint
    }

    func locate(recalibrate: Bool = false, passiveRecovery: Bool = false) {
        guard handle != 0, !localizing, !lensCalibrating, reading?.moving != true, let url = geometryURL else { return }
        positioningEnabled = true
        // Reserve a sequence for LiDAR and one for a camera-assisted retry.
        actionGeneration += 2
        let request = actionGeneration, h = handle, epoch = generation, f = frame, scale = geometryScale, robot = serial, revision = siteRevision
        rematchAfterLook = false
        localizing = true; candidates = []; placing = false; destination = nil
        if !passiveRecovery {
            error = nil
            if positionSearch.active { rotationState = .matching(searchTurns) }
        }
        actions.submit {
            var noMatch = false
            defer {
                if epoch == self.generation, request == self.actionGeneration {
                    self.localizing = false
                    if noMatch && !passiveRecovery { self.offerRotationIfNeeded(failedMatch: true) }
                    if passiveRecovery && self.candidates.isEmpty && !self.rotationState.canRetry {
                        self.rotationState = .stopped(self.error ?? "No position match yet. Checking fresh observations while Go2 stays still.")
                    }
                }
            }
            do {
                let mesh = try await SiteRobotGeometry.semantic(url, scale: scale)
                // The Linux service supplies and persists room references.
                var stored = RobotSavedMap(frame: f, modelDigest: "", robot: robot)
                guard request == self.actionGeneration, epoch == self.generation else { return }
                self.savedMap = stored; self.referenceCount = stored.surfaces.count
                if self.reading?.measurementsReady != true {
                    if passiveRecovery {
                        self.error = "Waiting for fresh LiDAR and odometry before matching again."
                    } else { self.waitForLocalizationMeasurements() }
                    return
                }
                var input = RobotFusionRequest(frame: f, architecture: mesh.architecture, furniture: mesh.furniture, reference: stored.surfaces)
                var sequence = request - 1
                var report = try await self.searchClient.fuse(h, sequence: sequence, request: input)
                guard request == self.actionGeneration, epoch == self.generation else { return }
                if !report.waitingForObservations, (report.candidates ?? []).isEmpty, self.hasLocalizationVideo {
                    input.visual = try await self.cameraHint(model: url, frame: f, revision: revision, request: request,
                                                           epoch: epoch, previous: stored.lens, recalibrate: recalibrate)
                    guard request == self.actionGeneration, epoch == self.generation else { return }
                    if self.lensSelection?.source == .measured { stored.lens = self.lensSelection?.lens }
                    self.savedMap = stored
                    if input.visual != nil {
                        sequence = request
                        report = try await self.searchClient.fuse(h, sequence: sequence, request: input)
                        guard request == self.actionGeneration, epoch == self.generation else { return }
                    }
                }
                if report.waitingForObservations {
                    if passiveRecovery {
                        self.error = "Waiting for fresh LiDAR and odometry before matching again."
                    } else { self.waitForLocalizationMeasurements() }
                    return
                }
                self.applyLocalizationReport(report, sequence: sequence)
                noMatch = (report.candidates ?? []).isEmpty
            } catch {
                if request == self.actionGeneration, epoch == self.generation {
                    if self.positionSearch.active { self.rotationState = .stopped(error.localizedDescription) }
                    self.positionSearch.cancel(); self.error = error.localizedDescription
                }
            }
        }
    }

    private func applyLocalizationReport(_ report: RobotFusionReport, sequence: UInt64) {
        fusionReport = report
        candidates = (report.candidates ?? []).map { SiteRobotCandidate(position: SitePoint(x:$0.X,y:$0.FloorY,z:$0.Z),yaw:$0.Yaw,rms:$0.RMS,coverage:$0.Coverage) }
        if !candidates.isEmpty { showRotationPrompt = false }
        candidateIndex = 0; matchSequence = sequence
        suggestionFreshness = candidates.isEmpty ? nil : RobotSuggestionFreshness(observationRevision: report.observationRevision, received: .now)
        if candidates.isEmpty { error = report.message }

        if !candidates.isEmpty {
            positionSearch.cancel(); rotationState = .idle
            error = nil
            confirmAutomaticPosition(report)
        }
    }

    private func confirmAutomaticPosition(_ report: RobotFusionReport) {
        // Only the server's unique, corroborated candidate can establish a pose.
        // Confirmation rechecks the observation epoch, age and robot motion.
        guard !report.waitingForObservations, report.tracking.selected >= 0,
              report.candidates?.count == 1, candidates.count == 1 else { return }
        confirmPosition()
    }

    func confirmPosition() {
        guard candidates.indices.contains(candidateIndex), handle != 0 else { return }
        automaticPaused = true
        localizing = false
        actionGeneration += 1
        let request = actionGeneration, h = handle, match = matchSequence, epoch = generation, f = frame, index = candidateIndex
        actions.submit {
            do {
                guard epoch == self.generation, request == self.actionGeneration else { return }
                try await self.searchClient.confirmLocalization(h, sequence: request, matchSequence: match, frame: f, candidate: index)
                guard epoch == self.generation, request == self.actionGeneration else { return }
                self.explorationEpoch = UUID()
                self.candidates = []; self.error = nil
                self.passiveLocalization.cancel()
                self.rotationState = .idle

            } catch {
                if epoch == self.generation, request == self.actionGeneration {
                    self.error = error.localizedDescription; self.candidates = []
                    self.localizing = false
                    self.passiveLocalization.start(after: self.telemetry.reading?.observationRevision)
                    self.rotationState = .stopped("Position changed before it could be applied. Checking fresh observations while Go2 stays still.")
                }
            }
        }
    }
}

#if os(macOS)
struct SiteRobotPanel: View {
    @ObservedObject var model: SiteRobotMapModel
    let session: UInt64
    let gatewayName: String
    let site: Site
    let modelURL: URL
    let availableHeight: CGFloat
    @Environment(\.scenePhase) private var scenePhase
    @State private var pairing = false
    @State private var expanded = false
    @State private var settingsExpanded = false
    @State private var contentHeight: CGFloat = 160

    private var panelContent: some View {
        VStack(alignment: .leading, spacing: 12) {
            HStack {
                Label("Go2", systemImage: "pawprint").font(.headline)
                Spacer()
                if !model.robots.isEmpty {
                    Button("Stop", systemImage: "stop.fill") { model.stop() }
                        .buttonStyle(.borderedProminent).tint(.red)
                        .keyboardShortcut(.escape, modifiers: [])
                }
                Button {
                    expanded = false
                } label: { Image(systemName: "xmark") }
                    .buttonStyle(.plain).accessibilityLabel("Close robot controls")
            }
            if expanded {
                if model.robots.isEmpty {
                    Text("Pair Go2 with \(gatewayName) to locate it on this floor.")
                        .font(.caption).foregroundStyle(.secondary)
                    Button("Pair Go2", systemImage: "link") { expanded = false; pairing = true }
                        .buttonStyle(.borderedProminent).disabled(session == 0)
                } else {
                    if model.robots.count > 1 {
                        Picker("Robot", selection: $model.serial) {
                            ForEach(model.robots) { Text($0.name.isEmpty ? $0.serial : $0.name).tag($0.serial) }
                        }.labelsHidden()
                    }
                    SiteRobotStatus(model: model, showsDetails: false)
                    if model.handle != 0 && model.reading?.disconnected != true {
                    if model.placing {
                        Text(model.anchor == nil ? "Click the floor beneath Go2." : "Click directly ahead of Go2 to set its heading.")
                            .font(.callout)
                        Button("Cancel alignment") { model.placing = false; model.anchor = nil }
                    } else if model.candidates.isEmpty {
                        HStack {
                            Spacer()
                            OverflowMenu {
                                Button("Select Go2") { model.selected = true }
                                Button("Place Manually") { model.beginAlignment() }.disabled(model.reading?.pose != true)
                            }
                                .accessibilityLabel("Position options")
                        }.buttonStyle(.bordered)
                    }
                    SiteRobotLocalizationControls(model: model)
                    if model.destination != nil {
                        Button("Move here", systemImage: "arrow.up.right") { model.command(move: true) }
                            .buttonStyle(.borderedProminent).tint(.green)
                            .disabled(model.reading?.ready != true || model.reading?.route.isEmpty != false)
                    }
                    if model.reading?.moving == true || model.destination != nil {
                        SiteRobotSupervisionSummary(model: model)
                    }
                    }
                    DisclosureGroup("Details", isExpanded: $settingsExpanded) {
                        VStack(alignment: .leading, spacing: 12) {
                            RobotLocalizationDiagnostics(model: model)
                            SiteRobotTimingControls(model: model)
                            Text("Click to preview · Right-click to move · Esc to stop")
                                .font(.caption2).foregroundStyle(.secondary)
                            Text("Position follows aligned odometry. LiDAR can retain old observations.")
                                .font(.caption2).foregroundStyle(.secondary)
                            HStack {
                                Button("Manage pairing") { model.stop(); expanded = false; pairing = true }
                            }.font(.caption)
                        }.padding(.top, 8)
                    }.font(.caption)
                }
            }
        }
        .padding(16).frame(width: 286)
        .transaction { $0.animation = nil }
        .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { contentHeight = $0 }
    }

    var body: some View {
        HStack(spacing: 12) {
            Button { expanded.toggle() } label: {
                VStack(alignment: .leading, spacing: 3) {
                    Label("Go2", systemImage: "pawprint").font(.headline)
                    Text(model.statusLabel).font(.caption).foregroundStyle(.secondary)
                        .lineLimit(2).multilineTextAlignment(.leading)
                }
                Image(systemName: "chevron.up.chevron.down").font(.caption)
            }
            .buttonStyle(.plain)
            .accessibilityLabel("Go2 controls")
            .accessibilityValue(expanded ? "Expanded" : "Collapsed")
            .popover(isPresented: $expanded, arrowEdge: .top) {
                ScrollView { panelContent }
                    .scrollBounceBehavior(.basedOnSize)
                    .frame(width: 286, height: min(contentHeight, min(480, max(160, availableHeight))))
            }
            Spacer()
            if !model.robots.isEmpty {
                Button("Stop", systemImage: "stop.fill") { model.stop() }
                    .buttonStyle(.borderedProminent).tint(.red)
                    .keyboardShortcut(.escape, modifiers: [])
            }
        }
        .padding(16).frame(width: 286)
        .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 16))
        .overlay(RoundedRectangle(cornerRadius: 16).strokeBorder(model.selected ? Color.green.opacity(0.5) : Color.white.opacity(0.1)))
        .onChange(of: model.selected) { _, selected in
            if selected { expanded = true }
        }
        .onChange(of: model.destination != nil) { _, hasDestination in
            if hasDestination { expanded = true }
        }
        .modifier(SiteRobotRotationPrompt(model: model, onStart: { expanded = true }))
        .task { await model.actions.run() }
        .task(id: session) { await model.load(session: session) }
        .task(id: "\(session)/\(model.serial)/\(site.id)/\(site.modelRevision)/\(scenePhase)/\(model.reconnectGeneration)") {
            await model.observe(session: session, site: site, modelURL: modelURL, active: scenePhase == .active)
        }
        .sheet(isPresented: $pairing, onDismiss: { model.actions.submit { await model.load(session: session) } }) {
            VStack {
                UnitreePairingView(session: session, deviceName: gatewayName)
                Button("Done") { pairing = false }.padding()
            }.frame(minWidth: 700, minHeight: 520)
        }
    }
}
#endif

struct SiteRobotRotationPrompt: ViewModifier {
    @ObservedObject var model: SiteRobotMapModel
    var enabled = true
    var onStart: () -> Void = {}

    func body(content: Content) -> some View {
        content.alert("Let Go2 find its position?", isPresented: Binding(
            get: { enabled && model.showRotationPrompt },
            set: { if !$0 { model.dismissRotationPrompt() } }
        )) {
            Button("Start discovery") {
                onStart()
                model.startRotationSearch()
            }.disabled(!model.canStartRotationSearch)
            Button("Not now", role: .cancel) { model.dismissRotationPrompt() }
        } message: {
            Text(model.exploreDuringSearch
                 ? "Go2 will turn and navigate to up to three nearby viewpoints on observed clear floor, stopping when it finds a position match. Keep Go2 in sight and Stop within reach."
                 : "Go2 will check clearance and turn in 60° steps to match its LiDAR observations. Keep Go2 in sight and its turning area clear.")
        }
    }
}

struct SiteRobotStatus: View {
    @ObservedObject var model: SiteRobotMapModel
    var showsDetails = true
    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 6) {
                Circle().fill(model.reading?.ready == true ? Color.green : .orange).frame(width: 6, height: 6)
                Text(model.rotationState == .idle ? model.statusLabel : "Go2 position search").font(.caption)
                if model.connecting { ProgressView().controlSize(.small) }
            }
            RobotRotationFeedback(model: model)
            if let message = model.statusMessage(showsDetails: showsDetails) {
                Text(message).font(.caption).foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if model.rotationState == .idle, let error = model.error, !error.isEmpty {
                Text(error).font(.caption).foregroundStyle(.orange)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if model.canReconnectRobot {
                Button("Reconnect Go2", systemImage: "arrow.clockwise") { model.reconnectRobot() }
                    .buttonStyle(.bordered)
                    .help("Restore live robot data. Discovery and movement stay stopped until you start them.")
            }
            if model.handle != 0 { SiteRobotObstacleStatus(model: model) }
        }.sheet(isPresented: $model.showLensCalibration) { RobotLensCalibrationView(model: model) }
    }
}

struct SiteRobotObstacleStatus: View {
    @ObservedObject var model: SiteRobotMapModel
    @ObservedObject private var telemetry: SiteRobotTelemetry

    init(model: SiteRobotMapModel) {
        self.model = model
        self.telemetry = model.telemetry
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            Toggle("Show navigation obstacles", isOn: $model.showObstacles).font(.caption)
            if model.showObstacles {
                if telemetry.reading?.aligned != true || model.placing || !model.candidates.isEmpty {
                    Text("Confirm or place Go2's position to show its obstacles on this floor.")
                        .font(.caption2).foregroundStyle(.secondary)
                } else if telemetry.reading?.hazardsReady != true {
                    Text("Waiting for fresh floor and obstacle data. The overlay is hidden.")
                        .font(.caption2).foregroundStyle(.secondary)
                } else {
                    HStack(spacing: 10) {
                        Label("Obstacle", systemImage: "square.fill").foregroundStyle(.red)
                        Label("Drop", systemImage: "square.fill").foregroundStyle(.orange)
                    }.font(.caption2)
                    Text(telemetry.reading?.hazards.isEmpty == true
                         ? "No obstacle footprints in the current scan. Unmarked floor may be unobserved."
                         : "Measured footprints on the floor. Unmarked floor may be unobserved.")
                        .font(.caption2).foregroundStyle(.secondary)
                }
            }
        }.fixedSize(horizontal: false, vertical: true)
    }
}

struct RobotRotationFeedback: View {
    @ObservedObject var model: SiteRobotMapModel

    var body: some View {
        if let title = model.rotationState.title {
            VStack(alignment: .leading, spacing: 8) {
                HStack(spacing: 8) {
                    if model.rotationState.canRetry {
                        Image(systemName: "exclamationmark.circle").foregroundStyle(.orange)
                    } else {
                        ProgressView().controlSize(.small)
                    }
                    Text(title).font(.caption.weight(.semibold))
                }
                if let detail = model.rotationState.detail {
                    Text(detail).font(.caption).foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }
                if model.rotationState.canRetry {
                    HStack {
                        Button("Try again") { model.offerRotationRetry() }
                            .accessibilityLabel("Try rotation again")
                            .disabled(!model.canStartRotationSearch)
                        Button("Place manually") { model.beginAlignment() }
                            .disabled(model.reading?.pose != true)
                    }.font(.caption).buttonStyle(.bordered)
                } else {
                    Button("Cancel search", role: .cancel) { model.stop() }
                        .font(.caption).buttonStyle(.bordered)
                }
            }
            .padding(10)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(.quaternary, in: RoundedRectangle(cornerRadius: 10))
            .accessibilityElement(children: .contain)
        }
    }
}

struct SiteRobotSupervisionSummary: View {
    @ObservedObject var model: SiteRobotMapModel
    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            if let warning = model.reading?.controlWarning, !warning.isEmpty {
                Text(warning).foregroundStyle(.orange)
            }
            Text(model.reading?.arrivalTiming == true
                 ? "Supervised · sensor age unverified. Keep Go2 in sight."
                 : "Keep Go2 in sight and the route clear.")
            if model.reading?.allowUnobservedFloor == true {
                Text("Supervised navigation: unobserved floor allowed. Keep Go2 in sight and Stop within reach.")
            } else if model.reading?.underBodyAllowance == true {
                Text("Hidden-floor departure enabled. Check beneath Go2.")
            }
        }.font(.caption2).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
    }
}

struct SiteRobotTimingControls: View {
    @ObservedObject var model: SiteRobotMapModel
    var body: some View {
        Toggle("Supervised navigation through unobserved floor", isOn: Binding(
            get: { model.reading?.allowUnobservedFloor ?? true },
            set: { model.setAllowUnobservedFloor($0) }
        )).font(.caption).disabled(model.reading == nil)
        Text("Allows unobserved floor along the route. Go2 stops and tries another route around detected obstacles or drops. Lost telemetry stops movement. Stay with Go2 and keep Stop within reach.")
            .font(.caption2).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
        Group {
            Toggle("Allow hidden floor beneath Go2", isOn: Binding(
                get: { model.reading?.underBodyAllowance ?? true },
                set: { model.setUnderBodyAllowance($0) }
            )).font(.caption).disabled(model.reading == nil)
            Text("Allows departure when the floor beneath Go2 is hidden from its sensors. Check that it is level and clear. Detected obstacles and drops still block movement.")
                .font(.caption2).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
        }
        if model.reading?.timingUnavailable == true || model.reading?.arrivalTiming == true {
            Toggle("Supervised arrival timing", isOn: Binding(
                get: { model.reading?.arrivalTiming == true },
                set: { model.setArrivalTiming($0) }
            )).font(.caption)
            Text(model.reading?.arrivalTiming == true
                 ? "Uses live packet arrivals. Sensor capture age is unverified. Stay with Go2 and keep Stop within reach."
                 : "This firmware rounds LiDAR timestamps. Supervised mode uses packet arrival times for this connection.")
                .font(.caption2).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
        }
    }
}

struct SiteRobotLocalizationControls: View {
    @ObservedObject var model: SiteRobotMapModel
    var body: some View {
        Toggle("Move between views during discovery", isOn: $model.exploreDuringSearch)
            .font(.caption)
            .disabled(model.localizing || model.reading?.moving == true)
        Text("Fill gaps by navigating to up to three nearby viewpoints on observed clear floor. Stops when a position match is found. Turn this off for rotation only.")
            .font(.caption2).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
        if let conclusion = model.searchConclusion {
            VStack(alignment: .leading, spacing: 8) {
                Text(conclusion).font(.caption).fixedSize(horizontal: false, vertical: true)
                HStack {
                    Button("Try discovery again") { model.offerRotationRetry() }
                        .disabled(!model.canStartRotationSearch)
                    Button("Place Manually") { model.beginAlignment() }
                        .disabled(model.reading?.pose != true)
                }.buttonStyle(.bordered)
            }
        } else if model.localizing && !model.isMatchingPassively && model.rotationState == .idle {
            ProgressView("Locating Go2…").font(.caption)
        } else if model.candidates.indices.contains(model.candidateIndex) {
            let candidate = model.candidates[model.candidateIndex]
            VStack(alignment: .leading, spacing: 8) {
                HStack {
                    Text("Position \(model.candidateIndex+1) of \(model.candidates.count)").font(.subheadline.weight(.semibold))
                    Spacer()
                    if model.candidates.count > 1 {
                        Button("Next") { model.candidateIndex = (model.candidateIndex+1) % model.candidates.count }
                    }
                }
                Text(candidate.coverage < 0.65 || candidate.rms > 0.20
                     ? "Weak match. Check the marker and heading before confirming."
                     : "Check that the marker and heading match Go2.")
                    .font(.caption).foregroundStyle(candidate.coverage < 0.65 || candidate.rms > 0.20 ? .orange : .secondary)
                    .fixedSize(horizontal: false, vertical: true)
                Text(String(format: "%.0f%% surface agreement, not position confidence.", candidate.coverage*100))
                    .font(.caption2).foregroundStyle(.secondary)
                Button("Confirm position") { model.confirmPosition() }
                    .buttonStyle(.borderedProminent)
            }
        }
        Button("Restart discovery", systemImage: "arrow.clockwise") { model.restartDiscovery() }
            .buttonStyle(.bordered)
            .disabled(!model.canRestartDiscovery)
            .help("Discard the chosen position and Go2’s saved references for this room, then start discovery again.")
        if let selection = model.lensSelection {
            Text(selection.label).font(.caption).foregroundStyle(.secondary)
        }
        Button(model.lensSelection == nil ? "Calibrate camera" : "Refine camera calibration", systemImage: "camera.aperture") {
            model.showLensCalibration = true
        }
        .buttonStyle(.bordered)
        .disabled(model.handle == 0 || model.reading?.moving == true || model.lensCalibrating)
    }
}

struct SiteRobotPositionConfirmation: View {
    @ObservedObject var model: SiteRobotMapModel
    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Label("Is Go2 here?", systemImage: "pawprint.fill").font(.headline)
            Text("Check its position and heading.").font(.caption).foregroundStyle(.secondary)
            if let error = model.error { Text(error).font(.caption).foregroundStyle(.orange) }
            HStack {
                Button("Confirm position") { model.confirmPosition() }.buttonStyle(.borderedProminent)
                Button("Restart discovery") { model.restartDiscovery() }.buttonStyle(.bordered)
                    .disabled(!model.canRestartDiscovery)
                    .help("Discard the chosen position and Go2’s saved references for this room, then start discovery again.")
                Button("Place manually") { model.beginAlignment() }.buttonStyle(.bordered)
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityLabel("Confirm Go2's estimated position")
    }
}
