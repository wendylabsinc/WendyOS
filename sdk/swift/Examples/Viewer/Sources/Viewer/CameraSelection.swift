import WendyCamera

/// Keep the first displayed ID even when its camera disappears on refresh.
struct CameraSelection {
    var id: Camera.ID?

    mutating func update(_ cameras: [Camera]) {
        if id == nil { id = cameras.first?.id }
    }

    func selected(in cameras: [Camera]) -> Camera? {
        guard let id else { return nil }
        let matches = cameras.filter { $0.id == id }
        return matches.count == 1 ? matches.first : nil
    }
}
