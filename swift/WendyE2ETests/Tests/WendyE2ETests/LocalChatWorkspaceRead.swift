#if os(Linux) || os(macOS)
    import Foundation

    extension LocalChatWire {
        struct WorkspaceRead: Codable {
            let path, callID, toolResult, finalAnswer: String
        }

        struct Reply {
            let text: String
            let finish: String
            let calls: [[String: Any]]
        }

        static func reply(_ body: Data) throws -> Reply {
            var frames = try body.split(separator: 10).filter {
                $0.starts(with: Data("data:".utf8))
            }
            .map { try frameText(Data($0.dropFirst(5))) }
            try require(frames.popLast() == "[DONE]", "Workspace response is missing final DONE")
            var text = ""
            var finishes: [String] = []
            var calls: [[String: Any]] = []
            for frame in frames {
                let event = try object(Data(frame.utf8))
                try require(
                    event["error"] == nil || event["error"] is NSNull,
                    "Workspace model returned an error"
                )
                try require(event["model"] as? String == "qwen2.5:0.5b", "Wrong workspace model")
                for choice in try objects(event["choices"]) {
                    try require(
                        choice["index"] as? Int == 0 && finishes.isEmpty,
                        "Invalid workspace choice ordering"
                    )
                    let delta = try object(
                        JSONSerialization.data(withJSONObject: choice["delta"] as Any)
                    )
                    text += delta["content"] as? String ?? ""
                    if let more = delta["tool_calls"], !(more is NSNull) {
                        calls += try objects(more)
                    }
                    if let finish = choice["finish_reason"] as? String, !finish.isEmpty {
                        finishes.append(finish)
                    }
                }
            }
            try require(finishes.count == 1, "Workspace reply must finish exactly once")
            return Reply(text: text, finish: finishes[0], calls: calls)
        }

        static func exchanges(
            _ conversations: [Conversation],
            gunzip: (Data, Bool) throws -> Data
        ) throws -> [([String: Any], Data)] {
            var result: [([String: Any], Data)] = []
            for conversation in conversations {
                var requests = conversation.request
                var responses = conversation.response
                while !requests.isEmpty {
                    try require(
                        requests.starts(with: Data("POST /v1/chat/completions HTTP/1.1\r\n".utf8)),
                        "Unexpected workspace request"
                    )
                    let request = try entity(requests, gunzip: gunzip)
                    try require(
                        request.headers["authorization"] == nil
                            && request.headers["transfer-encoding"] == nil,
                        "Unexpected workspace authorization/framing"
                    )
                    let size = request.headers["content-length"].flatMap(Int.init) ?? 0
                    try require(
                        size > 0 && size <= 4 << 20 && request.body.count == size,
                        "Invalid workspace request size"
                    )
                    requests.removeFirst(request.consumed)
                    try require(
                        responses.starts(with: Data("HTTP/1.1 200 ".utf8)),
                        "Workspace response did not succeed"
                    )
                    let response = try entity(responses, gunzip: gunzip)
                    try require(
                        response.headers["content-type"]?.split(separator: ";").first
                            == "text/event-stream",
                        "Workspace response is not SSE"
                    )
                    responses.removeFirst(response.consumed)
                    result.append((try object(request.body), response.body))
                }
                try require(responses.isEmpty, "Unmatched workspace response bytes")
            }
            return result
        }

        static func workspaceRead(
            capture: Data,
            events: [[String: Any]],
            prompt: String,
            value: String,
            gunzip: (Data, Bool) throws -> Data
        ) throws -> WorkspaceRead {
            let exchanges = try exchanges(conversations(capture), gunzip: gunzip)
            try require(exchanges.count == 2, "Expected two real workspace exchanges")
            let (initial, first) = exchanges[0]
            let (follow, last) = exchanges[1]
            try require(
                initial["model"] as? String == "qwen2.5:0.5b" && isTrue(initial["stream"]),
                "Wrong initial workspace model request"
            )
            try require(
                isTrue((initial["stream_options"] as? [String: Any])?["include_usage"]),
                "Workspace usage was not requested as a JSON boolean"
            )
            try require(
                initial["tool_choice"] == nil && initial["max_tokens"] as? Int == 256,
                "Wrong workspace tool/token configuration"
            )
            let tools = try objects(initial["tools"])
            try require(
                tools.contains {
                    ($0["function"] as? [String: Any])?["name"] as? String == "workspace_read"
                },
                "Workspace read was not advertised"
            )
            let initialJSON = String(
                decoding: try JSONSerialization.data(withJSONObject: initial),
                as: UTF8.self
            ).lowercased()
            try require(
                !initialJSON.contains(value)
                    && !String(decoding: first, as: UTF8.self).lowercased().contains(value),
                "Workspace value leaked before the read"
            )
            let messages = try objects(initial["messages"])
            try require(messages.count == 2, "Wrong initial workspace history")
            let system = messages[0]
            let user = messages[1]
            try require(
                system["role"] as? String == "system"
                    && (system["content"] as? String)?.contains(
                        "Startup skill (profiles/developer/SKILL.md)"
                    ) == true,
                "Missing developer startup skill"
            )
            try require(same(user, ["role": "user", "content": prompt]), "Wrong workspace prompt")
            let firstReply = try reply(first)
            try require(
                ["tool_calls", "stop"].contains(firstReply.finish) && !firstReply.calls.isEmpty,
                "Model did not request a real workspace read"
            )
            var name = ""
            var argumentText = ""
            var callID = ""
            for call in firstReply.calls {
                try require(call["index"] as? Int ?? 0 == 0, "Unexpected workspace tool index")
                let function = call["function"] as? [String: Any] ?? [:]
                name += function["name"] as? String ?? ""
                argumentText += function["arguments"] as? String ?? ""
                callID += call["id"] as? String ?? ""
            }
            if callID.isEmpty { callID = "wendy_call_0" }
            let arguments = try object(Data(argumentText.utf8))
            try require(
                name == "workspace_read" && arguments["path"] as? String == "fixture.txt",
                "Wrong workspace tool/path"
            )
            try require(
                Set(arguments.keys).isSubset(of: ["path", "offset", "limit"]),
                "Unexpected workspace tool arguments"
            )
            try require(
                follow["model"] as? String == initial["model"] as? String
                    && isTrue(follow["stream"]) && follow["tool_choice"] == nil,
                "Wrong follow-up model request"
            )
            try require(
                isTrue((follow["stream_options"] as? [String: Any])?["include_usage"]),
                "Workspace follow-up usage was not requested as a JSON boolean"
            )
            let history = try objects(follow["messages"])
            try require(
                history.count == 4 && same(Array(history.prefix(2)), [system, user]),
                "Workspace conversation history changed"
            )
            let assistant = history[2]
            let toolResult = history[3]
            try require(
                assistant["role"] as? String == "assistant"
                    && assistant["content"] as? String == firstReply.text,
                "Model's tool request text changed"
            )
            let repeated = try objects(assistant["tool_calls"])
            try require(repeated.count == 1, "Expected one repeated workspace call")
            let repeatedFunction = repeated[0]["function"] as? [String: Any] ?? [:]
            try require(
                repeated[0]["id"] as? String == callID
                    && repeatedFunction["name"] as? String == name,
                "Workspace tool identity changed"
            )
            try require(
                same(try object(Data(string(repeatedFunction["arguments"]).utf8)), arguments),
                "Workspace tool arguments changed"
            )
            let contents = "1: \(value)\n"
            try require(
                same(toolResult, ["role": "tool", "tool_call_id": callID, "content": contents]),
                "Model did not receive the actual workspace value"
            )
            let lastReply = try reply(last)
            try require(
                lastReply.finish == "stop" && lastReply.calls.isEmpty
                    && lastReply.text.contains(value),
                "Final answer did not use the workspace read"
            )
            try require(
                events.allSatisfy {
                    ($0["agent_id"] == nil || $0["agent_id"] is NSNull)
                        && !["approval", "error"].contains($0["type"] as? String ?? "")
                },
                "Unexpected delegation/approval/error"
            )
            let actions = events.filter { ($0["type"] as? String)?.hasPrefix("tool_") == true }
            try require(actions.count == 2, "Wrong workspace event count")
            let start = actions[0]
            let end = actions[1]
            try require(
                start["type"] as? String == "tool_start" && end["type"] as? String == "tool_result",
                "Wrong workspace event order"
            )
            try require(
                start["id"] as? String == callID && end["id"] as? String == callID
                    && start["tool"] as? String == name && end["tool"] as? String == name,
                "CLI/model tool identity mismatch"
            )
            try require(
                same(start["arguments"], arguments) && end["text"] as? String == contents,
                "CLI/model workspace result mismatch"
            )
            guard let final = events.last else {
                throw Failure(description: "Missing workspace CLI events")
            }
            try require(
                events.filter { $0["type"] as? String == "done" }.count == 1
                    && same(final, ["type": "done", "text": firstReply.text + lastReply.text]),
                "Wrong final workspace CLI event"
            )
            guard let startIndex = events.firstIndex(where: { same($0, start) }),
                let endIndex = events.firstIndex(where: { same($0, end) }), startIndex < endIndex
            else {
                throw Failure(description: "Invalid workspace CLI action order")
            }
            func text(_ slice: ArraySlice<[String: Any]>) -> String {
                slice.filter { $0["type"] as? String == "text" }.compactMap {
                    $0["text"] as? String
                }
                .joined()
            }
            try require(
                text(events[..<startIndex]) == firstReply.text,
                "CLI text precedes the wrong workspace action"
            )
            try require(
                !events[startIndex..<endIndex].contains { $0["type"] as? String == "text" },
                "CLI text interleaved with workspace read"
            )
            try require(
                text(events[endIndex...]) == lastReply.text,
                "CLI final text differs from provider"
            )
            return WorkspaceRead(
                path: "fixture.txt",
                callID: callID,
                toolResult: contents,
                finalAnswer: lastReply.text
            )
        }
    }

#endif
