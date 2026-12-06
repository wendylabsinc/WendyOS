import Foundation

struct AgentLifecycleIdentity: Equatable, Sendable {
    let version: String
    let os: String
    let cpuArchitecture: String
    let binarySha256: String
    let hostname: String

    init(
        version: String,
        os: String,
        cpuArchitecture: String,
        binarySha256: String,
        hostname: String
    ) {
        self.version = version
        self.os = os
        self.cpuArchitecture = cpuArchitecture
        self.binarySha256 = binarySha256
        self.hostname = hostname
    }

    init(grpcFrame: Data) throws {
        let frame = [UInt8](grpcFrame)
        guard frame.count >= 5, frame[0] == 0 else {
            throw AgentLifecycleIdentityError.invalidFrame
        }
        let size =
            UInt32(frame[1]) << 24 | UInt32(frame[2]) << 16 | UInt32(frame[3]) << 8
            | UInt32(frame[4])
        guard UInt64(frame.count - 5) == UInt64(size) else {
            throw AgentLifecycleIdentityError.invalidFrame
        }

        var fields = AgentLifecycleProtobufReader(bytes: Array(frame.dropFirst(5)))
        var values: [Int: String] = [:]
        while !fields.isAtEnd {
            let tag = try fields.varint()
            let number = Int(tag >> 3)
            let wireType = UInt8(tag & 7)
            guard number > 0 else { throw AgentLifecycleIdentityError.invalidMessage }
            if [1, 3, 4, 20, 21].contains(number), wireType == 2 {
                let bytes = try fields.lengthDelimited()
                guard let value = String(bytes: bytes, encoding: .utf8) else {
                    throw AgentLifecycleIdentityError.invalidMessage
                }
                values[number] = value
            } else {
                try fields.skip(wireType)
            }
        }

        version = values[1] ?? ""
        os = values[3] ?? ""
        cpuArchitecture = values[4] ?? ""
        binarySha256 = values[20] ?? ""
        hostname = values[21] ?? ""
    }
}

enum AgentLifecycleIdentityError: Error, Equatable {
    case invalidFrame
    case invalidMessage
}

private struct AgentLifecycleProtobufReader {
    private let bytes: [UInt8]
    private var offset = 0

    init(bytes: [UInt8]) { self.bytes = bytes }

    var isAtEnd: Bool { offset == bytes.count }

    mutating func varint() throws -> UInt64 {
        var value: UInt64 = 0
        for shift in stride(from: 0, to: 70, by: 7) {
            guard offset < bytes.count else { throw AgentLifecycleIdentityError.invalidMessage }
            let byte = bytes[offset]
            offset += 1
            guard shift != 63 || byte <= 1 else { throw AgentLifecycleIdentityError.invalidMessage }
            value |= UInt64(byte & 0x7f) << shift
            if byte & 0x80 == 0 { return value }
        }
        throw AgentLifecycleIdentityError.invalidMessage
    }

    mutating func lengthDelimited() throws -> [UInt8] {
        let length = try varint()
        guard length <= UInt64(bytes.count - offset) else {
            throw AgentLifecycleIdentityError.invalidMessage
        }
        let end = offset + Int(length)
        defer { offset = end }
        return Array(bytes[offset..<end])
    }

    mutating func skip(_ wireType: UInt8) throws {
        switch wireType {
        case 0:
            _ = try varint()
        case 1:
            try advance(8)
        case 2:
            _ = try lengthDelimited()
        case 5:
            try advance(4)
        default:
            throw AgentLifecycleIdentityError.invalidMessage
        }
    }

    private mutating func advance(_ count: Int) throws {
        guard count <= bytes.count - offset else {
            throw AgentLifecycleIdentityError.invalidMessage
        }
        offset += count
    }
}
