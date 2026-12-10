#if os(iOS)
    import SwiftUI
    import RoomPlan
    import AVFoundation
    import ARKit
    import Synchronization

    /// Capture the RoomPlan mesh and color observations in one AR coordinate frame.
    @MainActor
    public struct SiteRoomCapture: View {
        public static var isSupported: Bool { RoomCaptureSession.isSupported }
        private let completion: (Result<URL, Error>) -> Void
        private let requiresVisualReferences: Bool
        @Environment(\.dismiss) private var dismiss
        @Environment(\.scenePhase) private var scenePhase
        // StateObject defers construction until SwiftUI installs the view. An
        // eager @State initializer creates discarded ARSessions on view updates.
        @StateObject private var controller: SiteRoomCaptureController
        @State private var allowed = false
        @State private var denied = false

        public init(
            requiresVisualReferences: Bool = false,
            recordsCaptureLocation: Bool = true,
            completion: @escaping (Result<URL, Error>) -> Void
        ) {
            self.requiresVisualReferences = requiresVisualReferences
            self.completion = completion
            _controller = StateObject(wrappedValue: SiteRoomCaptureController(
                locationRecorder: recordsCaptureLocation ? SiteCaptureLocationRecorder() : nil
            ))
        }

        public var body: some View {
            NavigationStack {
                Group {
                    if denied {
                        ContentUnavailableView(
                            "Camera Access Needed",
                            systemImage: "camera",
                            description: Text("Allow camera access in Settings to scan the room.")
                        )
                    } else if allowed {
                        CaptureSurface(controller: controller)
                            .task(id: controller.scanning) {
                                if controller.scanning { await controller.references.run(session: controller.session) }
                            }
                    } else {
                        ProgressView("Opening Camera…")
                    }
                }
                .safeAreaInset(edge: .bottom) {
                    VStack(spacing: 6) {
                        if requiresVisualReferences {
                            Text("Walk around the area visible to your fixed camera. Include textured furniture and surfaces at different depths.")
                        } else {
                            Text("Include fixed features at different depths. For Go2, lower the camera to robot height at its usual starting spots and capture several headings.")
                        }
                        Text(controller.references.message).font(.caption)
                    }
                    .font(.callout).padding().background(.regularMaterial)
                }
                .navigationTitle("Scan Room")
                .toolbar {
                    ToolbarItem(placement: .cancellationAction) {
                        Button("Cancel") {
                            controller.cancel()
                            dismiss()
                        }
                    }
                    ToolbarItem(placement: .confirmationAction) {
                        Button("Finish") { controller.finish() }.disabled(
                            !allowed || !controller.scanning || (requiresVisualReferences && controller.references.landmarkCount < 120)
                        )
                    }
                }
                .overlay {
                    if controller.finishing {
                        ProgressView(controller.fittingColor ? "Fitting captured color…" : "Building Room…").padding().background(.regularMaterial)
                    }
                }
            }
            .task {

                let permission = await AVCaptureDevice.requestAccess(for: .video)
                guard !Task.isCancelled else { return }
                allowed = permission
                denied = !permission
                guard permission else { return }
                do {
                    let room = try await controller.result.value()
                    try Task.checkCancellation()
                    controller.finish()
                    let folder = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
                    try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
                    do {
                        let url = folder.appendingPathComponent("Room.usdz")
                        try room.export(to: url, exportOptions: .mesh)
                        var model = try Data(contentsOf: url)
                        var site = Site(name: "Room")
                        site.captureLocation = controller.captureLocation
                        var visualMap: SiteVisualMap?
                        let references = controller.references
                        if let error = references.captureError { throw error }
                        let hasLandmarks = references.landmarkCount >= 120
                        if requiresVisualReferences && !hasLandmarks { throw SiteLocalizationError.insufficientMap }
                        if hasLandmarks || references.hasColorFrames {
                            var transforms = Dictionary(uniqueKeysWithValues: room.walls.map { ($0.identifier, $0.transform) })
                            for surface in room.floors + room.doors + room.windows + room.openings { transforms[surface.identifier] = surface.transform }
                            for object in room.objects { transforms[object.identifier] = object.transform }
                            var aligned = true
                            do { try SiteScanCoordinates.verify(model: url, transforms: transforms) }
                            catch {
                                if hasLandmarks { throw error }
                                // A small, textureless scan may lack enough identified meshes
                                // to verify its AR frame. Its RoomPlan mesh is still usable.
                                aligned = false
                            }
                            if aligned && references.hasColorFrames {
                                controller.fittingColor = true
                                model = try await SiteGaussianLayer.fit(frames: references.colors.frames, in: model)
                            }
                            if hasLandmarks {
                                visualMap = try await references.snapshot(model: model, revision: site.modelRevision)
                            }
                        }
                        let archive = try SiteArchive(site: site, model: model, visualMap: visualMap)
                        let archiveURL = folder.appendingPathComponent("Room.wendysite")
                        try Task.checkCancellation()
                        try archive.data().write(to: archiveURL, options: .atomic)
                        completion(.success(archiveURL))
                    } catch {
                        try? FileManager.default.removeItem(at: folder)
                        throw error
                    }
                } catch is CancellationError {
                    controller.cancel()
                } catch {
                    controller.cancel()
                    completion(.failure(error))
                }
            }
            .onReceive(NotificationCenter.default.publisher(for: UIApplication.didReceiveMemoryWarningNotification)) { _ in
                controller.memoryWarning()
            }
            .onChange(of: scenePhase, initial: true) { _, phase in
                if phase == .background { controller.finishLocationCapture() }
            }
            .onDisappear { controller.cancel() }
        }
    }

    protocol SiteRoomCaptureSession: AnyObject {
        func run(configuration: RoomCaptureSession.Configuration)
        func stop()
    }

    extension RoomCaptureSession: SiteRoomCaptureSession {}

    @MainActor
    protocol SiteCaptureLocationRecording: AnyObject {
        func start()
        func stop() -> SiteCaptureLocation?
    }

    @MainActor
    @objc(WendySiteCaptureController)
    final class SiteRoomCaptureController: NSObject, ObservableObject, RoomCaptureViewDelegate {
        // RoomPlan and reference capture share the camera. Device recognition has
        // its own large image-processing buffers and is unnecessary during a scan.
        let session = ARSession()
        let references = SiteReferenceCapture()
        @Published private(set) var finishing = false
        @Published var fittingColor = false
        @Published private(set) var scanning = true
        nonisolated let result = AsyncCallback<CapturedRoom>()
        private var captureSession: (any SiteRoomCaptureSession)?
        nonisolated private let processingAllowed = Mutex(true)
        private var locationRecorder: (any SiteCaptureLocationRecording)?
        private(set) var captureLocation: SiteCaptureLocation?

        init(locationRecorder: (any SiteCaptureLocationRecording)? = nil) {
            self.locationRecorder = locationRecorder
            super.init()
        }
        nonisolated required init?(coder: NSCoder) { nil }
        nonisolated func encode(with coder: NSCoder) {}

        @discardableResult
        func start(_ captureSession: any SiteRoomCaptureSession) -> Bool {
            guard scanning, self.captureSession == nil else { return false }
            self.captureSession = captureSession
            captureSession.run(configuration: .init())
            locationRecorder?.start()
            return true
        }

        // The metadata belongs to the original scan, even if the app returns
        // to the foreground elsewhere while RoomPlan is still open.
        func finishLocationCapture() {
            if let locationRecorder, captureSession != nil {
                captureLocation = locationRecorder.stop()
            }
            locationRecorder = nil
        }

        private func stopCapture(keepingLocation: Bool = false) {
            // Finish, Cancel, onDisappear and dismantleUIView can all arrive for
            // one scan. RoomPlan owns the AR session pause; stop it exactly once.
            guard let active = captureSession else { return }
            finishLocationCapture()
            if !keepingLocation { captureLocation = nil }
            captureSession = nil
            active.stop()
        }

        func finish() {
            guard scanning else { return }
            scanning = false
            finishing = true
            references.stop()
            stopCapture(keepingLocation: true)
        }

        func memoryWarning() {
            // Starting RoomPlan's final reconstruction here would allocate more
            // memory at the point iOS has asked us to release it.
            guard scanning else { return }
            stop(with: SiteRoomCaptureError.memoryPressure)
        }

        func cancel() {
            stop(with: CancellationError())
        }

        private func stop(with error: Error) {
            processingAllowed.withLock { $0 = false }
            scanning = false
            finishing = false
            references.stop()
            result.finish(.failure(error))
            // Keep the delegate installed to reject RoomPlan's queued processing
            // callback. With no delegate, the view may process the room by default.
            stopCapture()
        }

        nonisolated func shouldProcess(error: Error?) -> Bool {
            guard processingAllowed.withLock({ $0 }) else { return false }
            guard let error else { return true }
            result.finish(.failure(error))
            return false
        }

        nonisolated func captureView(
            shouldPresent roomDataForProcessing: CapturedRoomData,
            error: Error?
        ) -> Bool {
            shouldProcess(error: error)
        }

        nonisolated func captureView(didPresent processedResult: CapturedRoom, error: Error?) {
            if let error { result.finish(.failure(error)) }
            else { result.finish(.success(processedResult)) }
        }
    }

    enum SiteRoomCaptureError: LocalizedError {
        case memoryPressure

        var errorDescription: String? {
            "The room scan stopped because this device is low on memory. Scan a smaller area and tap Finish sooner. This scan was not saved."
        }
    }

    private struct CaptureSurface: UIViewRepresentable {
        let controller: SiteRoomCaptureController
        func makeCoordinator() -> SiteRoomCaptureController { controller }
        func makeUIView(context: Context) -> RoomCaptureView {
            let view = RoomCaptureView(frame: .zero, arSession: controller.session)
            view.delegate = controller
            guard controller.start(view.captureSession) else { return view }
            if ARWorldTrackingConfiguration.supportsFrameSemantics(.sceneDepth),
               let configuration = controller.session.configuration?.copy() as? ARWorldTrackingConfiguration {
                configuration.frameSemantics.insert(.sceneDepth)
                controller.session.run(configuration)
            }
            return view
        }
        func updateUIView(_ view: RoomCaptureView, context: Context) {}
        static func dismantleUIView(_ view: RoomCaptureView, coordinator: SiteRoomCaptureController) {
            coordinator.cancel()
        }
    }
#endif
