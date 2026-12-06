#if os(Linux) || os(macOS)
    import Foundation
    import CoreFoundation

    /// Independent observation of the real loopback capture; never supplies model responses.
    enum LocalChatWire {
        struct Failure: Error, CustomStringConvertible {
            let description: String
        }

        struct Conversation {
            let request: Data
            let response: Data
            let clientClosed: Bool
        }

        struct Entity {
            let headers: [String: String]
            let body: Data
            let consumed: Int
        }

        static func require(_ condition: @autoclosure () throws -> Bool, _ message: String) throws {
            guard try condition() else { throw Failure(description: message) }
        }

        static func object(_ data: Data) throws -> [String: Any] {
            guard let value = try JSONSerialization.jsonObject(with: data) as? [String: Any] else {
                throw Failure(description: "Expected a captured JSON object")
            }
            return value
        }

        static func objects(_ value: Any?) throws -> [[String: Any]] {
            guard let values = value as? [[String: Any]] else {
                throw Failure(description: "Expected a captured JSON object array")
            }
            return values
        }

        static func string(_ value: Any?) throws -> String {
            guard let value = value as? String else {
                throw Failure(description: "Expected a captured string")
            }
            return value
        }

        static func isTrue(_ value: Any?) -> Bool {
            guard let number = value as? NSNumber else { return false }
            return CFGetTypeID(number) == CFBooleanGetTypeID() && number.boolValue
        }

        static func validateOptionalUsage(_ request: [String: Any]) throws {
            guard let raw = request["stream_options"], !(raw is NSNull) else { return }
            guard let options = raw as? [String: Any] else {
                throw Failure(description: "Invalid workspace stream options")
            }
            if let value = options["include_usage"] {
                guard let number = value as? NSNumber, CFGetTypeID(number) == CFBooleanGetTypeID()
                else {
                    throw Failure(description: "Workspace include_usage is not a JSON boolean")
                }
            }
        }

        static func frameText(_ data: Data) throws -> String {
            guard let text = String(data: data, encoding: .utf8) else {
                throw Failure(description: "Invalid UTF-8 SSE frame")
            }
            return text.trimmingCharacters(in: .whitespacesAndNewlines)
        }

        static func same(_ lhs: Any?, _ rhs: Any?) -> Bool {
            guard let lhs, let rhs else { return lhs == nil && rhs == nil }
            return NSDictionary(dictionary: ["value": lhs]).isEqual(to: ["value": rhs])
        }

        static func reassemble(_ parts: [UInt32: Data]) throws -> Data {
            guard let base = parts.keys.min() else { return Data() }
            var result = Data()
            for (sequence, data) in parts.sorted(by: { $0.key < $1.key }) {
                let offset = Int(sequence - base)
                try require(offset <= result.count, "Gap in captured TCP stream")
                let overlap = min(data.count, result.count - offset)
                try require(
                    result.subdata(in: offset..<(offset + overlap)) == data.prefix(overlap),
                    "Inconsistent captured TCP retransmission"
                )
                result.append(data.dropFirst(overlap))
            }
            return result
        }

        static func conversations(_ capture: Data) throws -> [Conversation] {
            let bytes = [UInt8](capture)
            try require(bytes.count >= 24, "Truncated pcap header")
            let magic = Array(bytes.prefix(4))
            try require(
                magic == [0xd4, 0xc3, 0xb2, 0xa1] || magic == [0xa1, 0xb2, 0xc3, 0xd4],
                "Unsupported pcap byte order"
            )
            let little = magic[0] == 0xd4
            func number(_ offset: Int, _ count: Int, littleEndian: Bool = false) throws -> UInt32 {
                try require(
                    offset >= 0 && offset + count <= bytes.count,
                    "Truncated packet integer"
                )
                let slice = bytes[offset..<(offset + count)]
                return (littleEndian ? Array(slice.reversed()) : Array(slice)).reduce(0) {
                    ($0 << 8) | UInt32($1)
                }
            }
            try require(try number(20, 4, littleEndian: little) == 1, "Expected Ethernet pcap")
            var streams: [UInt32: [[UInt32: Data]]] = [:]
            var connectionOrder: [UInt32] = []
            var closed: Set<UInt32> = []
            var offset = 24
            while offset < bytes.count {
                try require(offset + 16 <= bytes.count, "Truncated pcap packet header")
                let size = Int(try number(offset + 8, 4, littleEndian: little))
                let original = Int(try number(offset + 12, 4, littleEndian: little))
                try require(
                    size == original && (14...262_144).contains(size),
                    "Truncated/oversized pcap packet"
                )
                offset += 16
                try require(offset + size <= bytes.count, "Truncated captured packet")
                let end = offset + size
                defer { offset = end }
                guard try number(offset + 12, 2) == 0x0800 else { continue }
                let ip = offset + 14
                try require(
                    ip + 20 <= end && bytes[ip] >> 4 == 4 && bytes[ip + 9] == 6,
                    "Expected IPv4 TCP"
                )
                try require(
                    Array(bytes[(ip + 12)..<(ip + 20)]) == [127, 0, 0, 1, 127, 0, 0, 1],
                    "Capture escaped private loopback"
                )
                let ipLength = Int(try number(ip + 2, 2))
                let tcp = ip + 4 * Int(bytes[ip] & 15)
                let packetEnd = ipLength == 0 ? end : ip + ipLength
                try require(
                    tcp >= ip + 20 && tcp + 20 <= packetEnd && packetEnd <= end,
                    "Invalid IPv4/TCP length"
                )
                let source = try number(tcp, 2)
                let destination = try number(tcp + 2, 2)
                let sequence = try number(tcp + 4, 4)
                try require(source == 11434 || destination == 11434, "Unexpected captured port")
                let port = source == 11434 ? destination : source
                if source != 11434 && bytes[tcp + 13] & 5 != 0 { closed.insert(port) }
                let start = tcp + 4 * Int(bytes[tcp + 12] >> 4)
                try require(start >= tcp + 20 && start <= packetEnd, "Invalid TCP data offset")
                guard start < packetEnd else { continue }
                let data = Data(bytes[start..<packetEnd])
                let direction = source == 11434 ? 1 : 0
                if streams[port] == nil { connectionOrder.append(port) }
                var pair = streams[port, default: [[:], [:]]]
                if let previous = pair[direction][sequence], previous.count > data.count {
                    try require(previous.starts(with: data), "Conflicting captured retransmission")
                } else {
                    try require(
                        data.starts(with: pair[direction][sequence] ?? Data()),
                        "Conflicting captured retransmission"
                    )
                    pair[direction][sequence] = data
                }
                streams[port] = pair
            }
            var result: [Conversation] = []
            for port in connectionOrder {
                guard let pair = streams[port], !pair[0].isEmpty else { continue }
                let request = try reassemble(pair[0])
                guard request.starts(with: Data("POST /v1/chat/completions ".utf8)) else {
                    continue
                }
                try require(!pair[1].isEmpty, "Missing captured model response")
                result.append(
                    Conversation(
                        request: request,
                        response: try reassemble(pair[1]),
                        clientClosed: closed.contains(port)
                    )
                )
            }
            return result
        }

        /// Decode exactly one HTTP message, preserving byte counts for keep-alive streams.
        static func entity(
            _ message: Data,
            partial: Bool = false,
            gunzip: (Data, Bool) throws -> Data
        ) throws -> Entity {
            let bytes = [UInt8](message)
            let canonical = Data(bytes)
            guard let boundary = canonical.range(of: Data("\r\n\r\n".utf8)) else {
                throw Failure(description: "Incomplete captured HTTP headers")
            }
            let headerEnd = boundary.upperBound
            let lines = String(decoding: canonical[..<boundary.lowerBound], as: UTF8.self)
                .components(
                    separatedBy: "\r\n"
                )
            var headers: [String: String] = [:]
            for line in lines.dropFirst() {
                guard let colon = line.firstIndex(of: ":") else {
                    throw Failure(description: "Malformed captured HTTP header")
                }
                let key = line[..<colon].lowercased()
                let value = line[line.index(after: colon)...].trimmingCharacters(
                    in: .whitespaces
                )
                .lowercased()
                if let previous = headers[key] {
                    try require(
                        ![
                            "content-length", "transfer-encoding", "content-encoding",
                            "content-type",
                        ].contains(key),
                        "Duplicate captured HTTP framing header"
                    )
                    headers[key] = previous + ", " + value
                } else {
                    headers[key] = value
                }
            }
            try require(
                headers["content-length"] == nil || headers["transfer-encoding"] == nil,
                "Ambiguous captured HTTP framing"
            )
            if let encoding = headers["transfer-encoding"] {
                try require(encoding == "chunked", "Unsupported captured HTTP transfer encoding")
            }
            if let size = headers["content-length"] {
                try require(
                    !size.isEmpty && size.utf8.allSatisfy { (48...57).contains($0) }
                        && Int(size) != nil,
                    "Invalid captured HTTP content length"
                )
            }
            var body = Data()
            var position = headerEnd
            if headers["transfer-encoding"] == "chunked" {
                while true {
                    let tail = Data(bytes[position...])
                    guard let lineEnd = tail.range(of: Data("\r\n".utf8)) else {
                        try require(partial, "Incomplete HTTP chunk header")
                        position = bytes.count
                        break
                    }
                    let sizeText = String(decoding: tail[..<lineEnd.lowerBound], as: UTF8.self)
                        .split(
                            separator: ";",
                            omittingEmptySubsequences: false
                        )[0]
                    guard let size = Int(sizeText, radix: 16), size >= 0 else {
                        throw Failure(description: "Invalid HTTP chunk length")
                    }
                    position += lineEnd.upperBound
                    let available = min(size, bytes.count - position)
                    body.append(contentsOf: bytes[position..<(position + available)])
                    position += available
                    guard available == size && position + 2 <= bytes.count else {
                        try require(partial, "Truncated HTTP chunk")
                        position = bytes.count
                        break
                    }
                    try require(
                        Array(bytes[position..<(position + 2)]) == [13, 10],
                        "Invalid chunk terminator"
                    )
                    position += 2
                    if size == 0 { break }
                }
            } else if let size = headers["content-length"].flatMap(Int.init) {
                try require(size >= 0, "Negative HTTP content length")
                let available = min(size, bytes.count - position)
                try require(available == size || partial, "Truncated HTTP body")
                body = Data(bytes[position..<(position + available)])
                position += available
            } else {
                body = Data(bytes[position...])
                position = bytes.count
            }
            if headers["content-encoding"] == "gzip" { body = try gunzip(body, partial) }
            return Entity(headers: headers, body: body, consumed: position)
        }

        static func observe(
            _ capture: Data,
            prompt: String,
            interrupted: Bool,
            gunzip: (Data, Bool) throws -> Data
        ) throws -> Data {
            let conversations = try conversations(capture)
            try require(conversations.count == 1, "Expected exactly one model conversation")
            let conversation = conversations[0]
            let requestEntity = try entity(conversation.request, gunzip: gunzip)
            try require(
                requestEntity.consumed == conversation.request.count,
                "Extra bytes after the single model request"
            )
            let request = try object(requestEntity.body)
            try require(isTrue(request["stream"]), "Model request is not streaming")
            let options = request["stream_options"] as? [String: Any]
            try require(isTrue(options?["include_usage"]), "Model usage was not requested")
            let messages = try objects(request["messages"])
            try require(messages.count == 2, "Unexpected model conversation history")
            try require(
                messages[0]["role"] as? String == "system"
                    && !(try string(messages[0]["content"])).isEmpty,
                "Missing system prompt"
            )
            try require(
                same(messages[1], ["role": "user", "content": prompt]),
                "Wrong model prompt"
            )
            try require(
                !(try objects(request["tools"])).isEmpty && request["max_tokens"] as? Int == 256,
                "Wrong model tools/token limit"
            )
            try require(
                conversation.response.starts(with: Data("HTTP/1.1 200 ".utf8)),
                "Model returned a non-200 response"
            )
            let response = try entity(conversation.response, partial: interrupted, gunzip: gunzip)
            try require(
                response.consumed == conversation.response.count,
                "Extra bytes after the single model response"
            )
            try require(
                response.headers["content-type"]?.contains("text/event-stream") == true,
                "Model did not return SSE"
            )
            let model = try string(request["model"])
            var chunks: [String] = []
            var finishes: [String] = []
            var usage: [String: Any]?
            var done = false
            for line in response.body.split(separator: 10, omittingEmptySubsequences: false)
                .dropLast()
            where line.starts(with: Data("data:".utf8)) {
                let frame = Data(try frameText(Data(line.dropFirst(5))).utf8)
                try require(!done, "Model emitted SSE after DONE")
                if frame == Data("[DONE]".utf8) {
                    done = true
                    continue
                }
                let event = try object(frame)
                let choices = try objects(event["choices"])
                if event["model"] as? String != model {
                    try require(
                        interrupted && event["model"] as? String == ""
                            && (event["usage"] == nil || event["usage"] is NSNull),
                        "Mismatched SSE model"
                    )
                    for choice in choices {
                        try require(
                            same(choice["delta"], ["content": ""])
                                && choice["finish_reason"] as? String == nil,
                            "Unexpected interrupted SSE delta"
                        )
                    }
                }
                if let value = event["usage"] as? [String: Any], !value.isEmpty {
                    try require(usage == nil, "Duplicate usage frame")
                    usage = value
                }
                for choice in choices {
                    let delta = try object(
                        JSONSerialization.data(withJSONObject: choice["delta"] as Any)
                    )
                    try require(
                        (delta["tool_calls"] as? [Any])?.isEmpty != false,
                        "Unexpected model tool call"
                    )
                    if let text = delta["content"] as? String, !text.isEmpty { chunks.append(text) }
                    if let finish = choice["finish_reason"] as? String, !finish.isEmpty {
                        finishes.append(finish)
                    }
                }
            }
            try require(!chunks.isEmpty, "Missing real model text")
            if interrupted {
                try require(
                    conversation.clientClosed && finishes.isEmpty && !done && usage == nil,
                    "Interrupted model connection completed normally"
                )
            } else {
                try require(
                    finishes == ["stop"] && done && usage != nil,
                    "Incomplete model response"
                )
            }
            return try JSONSerialization.data(
                withJSONObject: [
                    "model": model, "chunks": chunks, "finishes": finishes,
                    "closed": conversation.clientClosed, "done": done,
                    "usage": usage as Any? ?? NSNull(),
                ],
                options: [.sortedKeys]
            )
        }
    }

#endif
