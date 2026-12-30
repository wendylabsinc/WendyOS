import Foundation

enum NativeBuffer {
    static func checked<Element>(start: UnsafeMutablePointer<Element>?, count: Int) throws -> UnsafeBufferPointer<Element> {
        guard count >= 0, count <= Int.max / max(1, MemoryLayout<Element>.stride), count == 0 || start != nil else {
            throw WendyError(message: "Invalid native buffer.")
        }
        return UnsafeBufferPointer(start: start, count: count)
    }

    static func file(_ path: UnsafeMutablePointer<CChar>?) throws -> URL {
        guard let path, let value = String(validatingCString: path), value.hasPrefix("/"), value != "/" else {
            throw WendyError(message: "Missing or invalid media path.")
        }
        return URL(fileURLWithPath: value)
    }
}

final class NativeStrings {
    private var pointers: [UnsafeMutablePointer<CChar>] = []

    func add(_ value: String) throws -> UnsafeMutablePointer<CChar> {
        guard !value.utf8.contains(0), let pointer = strdup(value) else {
            throw WendyError(message: "Cannot encode native argument.")
        }
        pointers.append(pointer)
        return pointer
    }

    deinit { pointers.forEach { free($0) } }
}
