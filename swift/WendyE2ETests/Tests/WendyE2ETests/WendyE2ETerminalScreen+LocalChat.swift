#if os(Linux) || os(macOS)
    import Foundation
    import WendyE2ETesting

    extension WendyE2ETerminalScreen {
        func localChatPhase(prompt: String) -> (String, String)? {
            guard rows == 48, columns == 128 else { return nil }
            let lines = display.map { $0.trimmingCharacters(in: .whitespaces) }
            guard lines[0].hasSuffix("fleet · ollama · qwen2.5:0.5b"),
                lines[0].contains("WENDY CHAT")
            else { return nil }
            let viewport = Array(lines[4..<(rows - 7)])
            let status = lines[rows - 7]
            let idle = status == "Ready · mic muted" && lines[rows - 1].contains("Enter send")
            if idle && !viewport.contains("You") && viewport.contains("Build something with Wendy")
            {
                return ("ready", "")
            }
            guard let start = viewport.firstIndex(of: "You"), start + 4 <= viewport.count,
                Array(viewport[(start + 1)..<(start + 4)]) == [prompt, "", "Wendy"]
            else { return nil }
            let answer = viewport.dropFirst(start + 4).joined(separator: " ").split(
                whereSeparator: {
                    $0.isWhitespace
                }).joined(separator: " ")
            if !answer.isEmpty && idle { return ("complete", answer) }
            if !answer.isEmpty && status.contains("Responding · mic muted")
                && lines[rows - 1].contains("Enter queue")
            {
                return ("streaming", answer)
            }
            return nil
        }
    }

#endif
