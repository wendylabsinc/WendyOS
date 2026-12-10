#if os(macOS)
import SwiftUI
import UniformTypeIdentifiers

struct Go2VoxelSource: Hashable, Codable {
    let session: UInt64
    let serial: String
}

struct Go2VoxelMapButton: View {
    @Environment(\.openWindow) private var openWindow
    let session: UInt64
    let serial: String

    var body: some View {
        Button("View raw voxel map", systemImage: "cube.transparent") {
            openWindow(value: Go2VoxelSource(session: session, serial: serial))
        }
        .disabled(session == 0 || serial.isEmpty)
        .help("View raw voxel map")
    }
}

enum VoxelMapAngle: String, CaseIterable {
    case orbit = "3D", top = "Top"
}

struct VoxelMapDisplay: Equatable {
    let angle: VoxelMapAngle
    let fit: Int
    let heights: ClosedRange<Float>
    let visibleHeights: ClosedRange<Float>
    let resolution: Float

    // The same colors mark the measured height range in the scene and legend.
    static let palette: [SIMD3<Float>] = [
        SIMD3(0.08, 0.22, 0.60), SIMD3(0.05, 0.80, 0.40), SIMD3(1, 0.56, 0.06),
    ]
    static var legend: LinearGradient {
        LinearGradient(colors: palette.map { Color(.sRGBLinear, red: Double($0.x), green: Double($0.y), blue: Double($0.z)) },
                       startPoint: .leading, endPoint: .trailing)
    }

    func color(at z: Float) -> SIMD4<Float> {
        let t = min(1, max(0, (z - heights.lowerBound) / max(heights.upperBound - heights.lowerBound, resolution)))
        let i = t < 0.5 ? 0 : 1
        let rgb = Self.palette[i] + (Self.palette[i + 1] - Self.palette[i]) * (2 * t - Float(i))
        return SIMD4(rgb, 1)
    }
}

private final class Go2VoxelSnapshot: Sendable {
    let id = UUID()
    let file: URL
    let points: [SIMD3<Float>]
    let count: Int
    let resolution: Double
    let received: Date
    let heights: ClosedRange<Float>

    init(file: URL, map: WDUnitreeVoxelMap) {
        self.file = file
        points = UnsafeBufferPointer(start: map.preview, count: map.preview_count).map { SIMD3($0.x, $0.y, $0.z) }
        var low = points.first?.z ?? 0, high = low
        for point in points {
            low = min(low, point.z)
            high = max(high, point.z)
        }
        heights = low...high
        count = map.voxel_count
        resolution = map.resolution
        received = Date(timeIntervalSince1970: Double(map.received_unix_nanos) / 1e9)
    }

    deinit { try? FileManager.default.removeItem(at: file) }

    static func capture(_ source: Go2VoxelSource) async throws -> Go2VoxelSnapshot {
        let attempt = WDUnitreeAttemptCreate()
        defer { WDUnitreeAttemptFree(attempt) }
        return try await withTaskCancellationHandler {
            try await BlockingWork.run(on: .global(qos: .userInitiated)) {
                let url = FileManager.default.temporaryDirectory.appendingPathComponent("go2-\(UUID()).ply")
                return try GoClient.withCString(source.serial) { serial in
                    try GoClient.withCString(url.path) { path in
                        guard let p = WDUnitreeCaptureVoxelMap(attempt, source.session, serial, path) else {
                            throw WendyError(message: "Missing Go2 voxel map.")
                        }
                        defer { WDUnitreeVoxelMapFree(p) }
                        try GoClient.check(p.pointee.status)
                        return Go2VoxelSnapshot(file: url, map: p.pointee)
                    }
                }
            }
        } onCancel: {
            WDUnitreeAttemptCancel(attempt)
        }
    }
}

struct Go2VoxelMapView: View {
    let source: Go2VoxelSource
    @State private var snapshot: Go2VoxelSnapshot?
    @State private var angle = VoxelMapAngle.orbit
    @State private var fit = 0
    @State private var slicing = false
    @State private var heightFraction = 0.5
    @State private var request = 0
    @State private var loading = true
    @State private var error: String?
    @State private var exporting = false
    @State private var actions = AsyncActions()

    var body: some View {
        VStack(spacing: 0) {
            HStack {
                Text(source.serial).font(.headline)
                Spacer()
                Button("Refresh", systemImage: "arrow.clockwise") { request += 1 }
                    .disabled(loading)
                Button("Export PLY", systemImage: "square.and.arrow.up") { export() }
                    .disabled(snapshot == nil || exporting)
            }.padding()
            Divider()
            if let error { FailureNote(message: error).padding() }
            if let snapshot {
                if snapshot.count > 0 {
                    let heights = snapshot.heights
                    let sliceHeight = heights.lowerBound + Float(heightFraction) * (heights.upperBound - heights.lowerBound)
                    let halfSlice = Float(snapshot.resolution) * 1.5
                    let slice = max(heights.lowerBound, sliceHeight - halfSlice)...min(heights.upperBound, sliceHeight + halfSlice)
                    let display = VoxelMapDisplay(angle: angle, fit: fit, heights: heights,
                                                  visibleHeights: slicing ? slice : heights, resolution: Float(snapshot.resolution))
                    DataVisualPointCloud(points: snapshot.points, sampleID: 0, recording: snapshot.id, voxelDisplay: display)
                        .accessibilityLabel("Go2 voxel map colored by height")
                        .overlay {
                            if slicing && !snapshot.points.contains(where: { slice.contains($0.z) }) {
                                Text("No preview points in this slice").font(.callout)
                                    .padding(8).background(.regularMaterial, in: RoundedRectangle(cornerRadius: 8))
                                    .allowsHitTesting(false)
                            }
                        }
                        .overlay(alignment: .topTrailing) {
                            HStack {
                                Picker("View", selection: $angle) {
                                    ForEach(VoxelMapAngle.allCases, id: \.self) { Text($0.rawValue).tag($0) }
                                }.labelsHidden().pickerStyle(.segmented).fixedSize()
                                Button("Fit", systemImage: "arrow.up.left.and.arrow.down.right") { fit += 1 }
                                    .help("Fit the map in the window")
                            }.padding(8).background(.regularMaterial, in: RoundedRectangle(cornerRadius: 8)).padding(12)
                        }
                    if heights.lowerBound < heights.upperBound {
                        HStack(spacing: 10) {
                            Toggle("Height slice", isOn: $slicing).toggleStyle(.checkbox)
                            if slicing {
                                Slider(value: $heightFraction, in: 0...1)
                                    .accessibilityLabel("Slice height")
                                    .accessibilityValue(Text("\(sliceHeight, specifier: "%.2f") metres"))
                                Text("\(slice.lowerBound, specifier: "%.2f") to \(slice.upperBound, specifier: "%.2f") m")
                                    .monospacedDigit()
                            }
                            Spacer(minLength: 0)
                            Text("\(heights.lowerBound, specifier: "%.1f") m")
                            Capsule().fill(VoxelMapDisplay.legend).frame(width: 64, height: 6)
                            Text("\(heights.upperBound, specifier: "%.1f") m")
                        }.font(.caption).padding(.horizontal).padding(.top, 10)
                    }
                } else {
                    ContentUnavailableView("No occupied voxels", systemImage: "cube.transparent")
                }
                HStack {
                    Text("\(snapshot.count) occupied voxels · \(snapshot.resolution * 100, specifier: "%.1f") cm")
                    Spacer()
                    Text("Received \(snapshot.received.formatted(date: .abbreviated, time: .standard))")
                }.font(.caption).padding(.horizontal).padding(.top, 8)
                Text("Go2 odometry · Height on Z · Drag to orbit, scroll to zoom")
                    .font(.caption).foregroundStyle(.secondary).padding(8)
                if slicing || snapshot.points.count < snapshot.count {
                    Text("Preview uses \(snapshot.points.count) points. Export includes all \(snapshot.count) voxels.")
                        .font(.caption).padding(.bottom, 8)
                }
            } else if loading {
                ProgressView("Waiting for Go2 voxel map…").frame(maxWidth: .infinity, maxHeight: .infinity)
            } else {
                Spacer()
            }
        }
        .frame(minWidth: 480, minHeight: 320)
        .task { await actions.run() }
        .task(id: request) {
            loading = true
            error = nil
            defer { if !Task.isCancelled { loading = false } }
            do { snapshot = try await Go2VoxelSnapshot.capture(source) }
            catch { if !Task.isCancelled { self.error = error.localizedDescription } }
        }
    }

    private func export() {
        guard let snapshot else { return }
        let panel = NSSavePanel()
        panel.allowedContentTypes = [UTType(filenameExtension: "ply") ?? .data]
        panel.nameFieldStringValue = "go2-\(source.serial)-voxels.ply"
        guard panel.runModal() == .OK, let url = panel.url else { return }
        exporting = true
        actions.submit {
            defer { exporting = false }
            do {
                try await BlockingWork.run(on: .global(qos: .userInitiated)) {
                    try Data(contentsOf: snapshot.file, options: .mappedIfSafe).write(to: url, options: .atomic)
                }
            } catch { self.error = error.localizedDescription }
        }
    }
}
#endif
