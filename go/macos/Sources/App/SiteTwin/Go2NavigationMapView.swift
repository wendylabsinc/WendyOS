#if os(macOS)
import AppKit
import SwiftUI

struct Go2NavigationMapView: View {
    @ObservedObject var model: SiteRobotMapModel
    let reading: SiteRobotReading
    let showRoom: () -> Void
    @State private var previewPoint: CGPoint?

    var body: some View {
        ZStack(alignment: .topTrailing) {
            Color(nsColor: LocalFloorCanvas.background)
            if let map = reading.localMap, map.height > 0 {
                let handle = model.handle
                let canOrder = map.navigable && (!model.localizing || model.isMatchingPassively)
                LocalFloorDrawing(map: map) { point, immediate in
                    previewPoint = immediate ? nil : point
                    model.localPoint(point, mapEpoch: map.epoch, sourceHandle: handle, move: immediate)
                }
                .accessibilityLabel("Go2 local floor map")
                .overlay(alignment: .topLeading) {
                    VStack(alignment: .leading, spacing: 7) {
                        Text("Go2 local map").font(.headline)
                        HStack(spacing: 12) {
                            key("Floor", LocalFloorCanvas.floor)
                            key("Obstacle", LocalFloorCanvas.obstacle)
                            key("Drop", LocalFloorCanvas.drop)
                            key("Unknown", LocalFloorCanvas.background)
                        }
                        if let viewpoint = map.viewpointRoute.last {
                            let distance = hypot(viewpoint.x - map.position.x, -viewpoint.z - map.position.y)
                            HStack(spacing: 4) {
                                Image(systemName: "target").foregroundStyle(Color(nsColor: LocalFloorCanvas.viewpoint))
                                Text("Next viewpoint · \(distance, specifier: "%.1f") m away")
                            }
                        } else if !canOrder {
                            Text(model.localizing ? model.statusLabel : reading.message)
                        } else if let error = model.error {
                            Text(error).foregroundStyle(.orange)
                        } else if reading.moving {
                            Text(reading.message)
                        } else {
                            Text(reading.allowUnobservedFloor ? "Click floor or unknown space to preview · Right-click to move" : "Click measured floor to preview · Right-click to move")
                        }
                        if canOrder, !reading.moving, model.error == nil, let goal = map.route.last, let previewPoint,
                           hypot(goal.x - previewPoint.x, goal.z + previewPoint.y) < 0.0001 {
                            Button("Move here", systemImage: "arrow.up.right") {
                                model.localPoint(CGPoint(x: goal.x, y: -goal.z), mapEpoch: map.epoch, sourceHandle: handle, move: true)
                            }.buttonStyle(.borderedProminent)
                        }
                    }
                    .font(.caption).padding(12)
                    .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 12))
                    .padding(.leading, 16).padding(.top, 84)
                }
            } else {
                ContentUnavailableView("Waiting for Go2’s floor map", systemImage: "map",
                    description: Text(reading.localMap == nil ? "Update Digital Twin on the gateway to view the local map." : reading.message))
            }
            Button(model.candidates.isEmpty ? "Room view" : "Review suggested position", systemImage: "square.3.layers.3d", action: showRoom)
                .buttonStyle(.bordered).padding(16)
        }
        .environment(\.colorScheme, .dark)
    }

    private func key(_ label: String, _ color: NSColor) -> some View {
        HStack(spacing: 4) {
            RoundedRectangle(cornerRadius: 2)
                .fill(Color(nsColor: color))
                .overlay(RoundedRectangle(cornerRadius: 2).stroke(.secondary.opacity(0.5)))
                .frame(width: 10, height: 10)
            Text(label)
        }
    }
}

private struct LocalFloorDrawing: NSViewRepresentable {
    let map: Go2LocalMap
    let choose: (CGPoint, Bool) -> Void

    func makeNSView(context: Context) -> LocalFloorCanvas { LocalFloorCanvas() }
    func updateNSView(_ view: LocalFloorCanvas, context: Context) {
        view.update(map: map, choose: choose)
    }
}

// AppKit uses a lower-left origin, matching the odometry grid. The same
// transform draws the cells, heading and route and resolves both mouse buttons.
private final class LocalFloorCanvas: NSView {
    static let background = NSColor(srgbRed: 0.12, green: 0.16, blue: 0.18, alpha: 1)
    static let floor = NSColor(srgbRed: 0.81, green: 0.87, blue: 0.84, alpha: 1)
    static let obstacle = NSColor(srgbRed: 0.39, green: 0.50, blue: 0.55, alpha: 1)
    static let drop = NSColor(srgbRed: 0.96, green: 0.58, blue: 0.27, alpha: 1)
    static let viewpoint = NSColor(srgbRed: 0.66, green: 0.42, blue: 0.98, alpha: 1)
    private let accent = NSColor(srgbRed: 0.0, green: 0.43, blue: 0.42, alpha: 1)
    private var map: Go2LocalMap?
    private var choose: ((CGPoint, Bool) -> Void)?
    private var layers: [CGPath] = []
    private var pan = CGPoint.zero
    private var zoom = 1.0
    private var mouseStart: CGPoint?
    private var dragStart = CGPoint.zero
    private var dragging = false

    func update(map: Go2LocalMap, choose: @escaping (CGPoint, Bool) -> Void) {
        if self.map?.width != map.width || self.map?.cells != map.cells {
            let paths = (0..<3).map { _ in CGMutablePath() }
            for y in 0..<map.height {
                var x = 0
                while x < map.width {
                    let start = x, kind = map.cells[y * map.width + x]
                    repeat { x += 1 } while x < map.width && map.cells[y * map.width + x] == kind
                    if (1...3).contains(kind) {
                        paths[Int(kind) - 1].addRect(CGRect(x: start, y: y, width: x - start, height: 1))
                    }
                }
            }
            layers = paths
        }
        if self.map?.epoch != map.epoch { pan = .zero; zoom = 1 }
        self.map = map
        self.choose = choose
        needsDisplay = true
    }

    private func transform(_ map: Go2LocalMap) -> CGAffineTransform {
        let usable = bounds.insetBy(dx: 24, dy: min(82, bounds.height * 0.15))
        let scale = max(1, min(usable.width / CGFloat(map.width), usable.height / CGFloat(map.height)))
        let pixels = scale * zoom
        return CGAffineTransform(translationX: usable.midX + pan.x - CGFloat(map.width) * pixels / 2,
                                 y: usable.midY + pan.y - CGFloat(map.height) * pixels / 2).scaledBy(x: pixels, y: pixels)
    }

    override func draw(_ dirtyRect: NSRect) {
        guard let map, let context = NSGraphicsContext.current?.cgContext else { return }
        let grid = transform(map)
        func screen(_ point: CGPoint) -> CGPoint {
            CGPoint(x: (point.x - map.origin.x) / map.resolution, y: (point.y - map.origin.y) / map.resolution).applying(grid)
        }
        context.saveGState()
        context.concatenate(grid)
        context.setShouldAntialias(false)
        for (path, color) in zip(layers, [Self.floor, Self.obstacle, Self.drop]) {
            context.setFillColor(color.cgColor)
            context.addPath(path)
            context.fillPath()
        }
        context.restoreGState()
        // A metre grid gives the scan a scale as the operator pans and zooms.
        let lower = bounds.origin.applying(grid.inverted())
        let upper = CGPoint(x: bounds.maxX, y: bounds.maxY).applying(grid.inverted())
        let minX = ceil(map.origin.x + lower.x * map.resolution), maxX = map.origin.x + upper.x * map.resolution
        let minY = ceil(map.origin.y + lower.y * map.resolution), maxY = map.origin.y + upper.y * map.resolution
        context.setLineWidth(0.5)
        context.setStrokeColor(NSColor.gray.withAlphaComponent(0.35).cgColor)
        for x in stride(from: minX, through: maxX, by: 1) {
            let sx = screen(CGPoint(x: x, y: 0)).x
            context.move(to: CGPoint(x: sx, y: bounds.minY))
            context.addLine(to: CGPoint(x: sx, y: bounds.maxY))
        }
        for y in stride(from: minY, through: maxY, by: 1) {
            let sy = screen(CGPoint(x: 0, y: y)).y
            context.move(to: CGPoint(x: bounds.minX, y: sy))
            context.addLine(to: CGPoint(x: bounds.maxX, y: sy))
        }
        context.strokePath()
        let hasViewpoint = !map.viewpointRoute.isEmpty
        let route = hasViewpoint ? map.viewpointRoute : map.route
        if let last = route.last {
            context.saveGState()
            context.setStrokeColor((hasViewpoint ? Self.viewpoint : accent).cgColor)
            context.setLineWidth(3)
            context.setLineJoin(.round)
            if hasViewpoint { context.setLineDash(phase: 0, lengths: [5, 4]) }
            context.beginPath()
            context.move(to: screen(map.position))
            for p in route { context.addLine(to: screen(CGPoint(x: p.x, y: -p.z))) }
            context.strokePath()
            let end = screen(CGPoint(x: last.x, y: -last.z))
            context.setFillColor(NSColor.white.cgColor)
            context.setLineDash(phase: 0, lengths: [])
            let radius: CGFloat = hasViewpoint ? 8 : 5
            let marker = CGRect(x: end.x - radius, y: end.y - radius, width: 2 * radius, height: 2 * radius)
            context.fillEllipse(in: marker)
            context.strokeEllipse(in: marker)
            if hasViewpoint {
                context.setFillColor(Self.viewpoint.cgColor)
                context.fillEllipse(in: marker.insetBy(dx: 5, dy: 5))
            }
            context.restoreGState()
        }
        let metre = grid.a / map.resolution
        let distance = metre > 130 ? 0.5 : 1.0
        let length = distance * metre
        let scaleEnd = CGPoint(x: bounds.maxX - 24, y: bounds.maxY - 60)
        context.setStrokeColor(NSColor.white.cgColor)
        context.setLineWidth(2)
        context.strokeLineSegments(between: [CGPoint(x: scaleEnd.x - length, y: scaleEnd.y), scaleEnd])
        let scaleLabel = NSAttributedString(string: distance == 1 ? "1 m" : "50 cm", attributes: [
            .foregroundColor: NSColor.white, .backgroundColor: Self.background, .font: NSFont.systemFont(ofSize: 11)])
        scaleLabel.draw(at: CGPoint(x: scaleEnd.x - scaleLabel.size().width, y: scaleEnd.y + 3))
        let center = screen(map.position)
        context.saveGState()
        context.translateBy(x: center.x, y: center.y)
        context.rotate(by: map.yaw)
        context.move(to: CGPoint(x: 13, y: 0))
        context.addLine(to: CGPoint(x: -8, y: 8))
        context.addLine(to: CGPoint(x: -5, y: 0))
        context.addLine(to: CGPoint(x: -8, y: -8))
        context.closePath()
        context.setFillColor(accent.cgColor)
        context.setStrokeColor(NSColor.white.cgColor)
        context.setLineWidth(2)
        context.drawPath(using: .fillStroke)
        context.restoreGState()
        let label = NSAttributedString(string: "Go2", attributes: [.font: NSFont.boldSystemFont(ofSize: 11),
            .foregroundColor: NSColor.white])
        let badge = CGRect(x: center.x - label.size().width / 2 - 6, y: center.y - 30,
                           width: label.size().width + 12, height: label.size().height + 4)
        Self.background.setFill()
        NSBezierPath(roundedRect: badge, xRadius: 6, yRadius: 6).fill()
        label.draw(at: CGPoint(x: badge.minX + 6, y: badge.minY + 2))
    }

    private func pick(_ event: NSEvent, move: Bool) {
        guard let map else { return }
        let cell = convert(event.locationInWindow, from: nil).applying(transform(map).inverted())
        choose?(CGPoint(x: map.origin.x + cell.x * map.resolution, y: map.origin.y + cell.y * map.resolution), move)
    }

    override func mouseDown(with event: NSEvent) {
        mouseStart = event.locationInWindow
        dragStart = pan
        dragging = false
    }
    override func mouseDragged(with event: NSEvent) {
        guard let mouseStart else { return }
        let dx = event.locationInWindow.x - mouseStart.x, dy = event.locationInWindow.y - mouseStart.y
        guard dragging || hypot(dx, dy) > 3 else { return }
        dragging = true
        pan = CGPoint(x: dragStart.x + dx, y: dragStart.y + dy)
        needsDisplay = true
    }
    override func mouseUp(with event: NSEvent) {
        if mouseStart != nil && !dragging { pick(event, move: event.modifierFlags.contains(.control)) }
        mouseStart = nil
    }
    override func scrollWheel(with event: NSEvent) {
        guard let map else { return }
        let cursor = convert(event.locationInWindow, from: nil)
        let cell = cursor.applying(transform(map).inverted())
        zoom = max(0.5, min(6, zoom * exp(event.scrollingDeltaY * 0.025)))
        let moved = cell.applying(transform(map))
        pan.x += cursor.x - moved.x
        pan.y += cursor.y - moved.y
        needsDisplay = true
    }
    override func rightMouseDown(with event: NSEvent) { pick(event, move: true) }
}
#endif
