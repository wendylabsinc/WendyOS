#if os(macOS) || os(Linux)
    import CWendyProcess
    import Foundation
    import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    // Called only by the dedicated supervisor's --live entry point.
    func runLiveSupervisor(at directory: URL) throws {
        do {
            try superviseLiveProcess(at: directory)
        } catch {
            // Pipe mode closes this supervisor's stdio after spawn. Never try
            // to diagnose a later failure through a closed FileHandle; report
            // only sanitized metadata through the private control directory.
            let failureURL = directory.appendingPathComponent("failure")
            if !FileManager.default.fileExists(atPath: failureURL.path) {
                try? JSONEncoder().encode(
                    WendyLiveFailure(
                        operation: "supervision",
                        code: (error as? SupervisionFailure)?.number ?? EIO
                    )
                ).write(to: failureURL, options: .atomic)
            }
            exit(125)
        }
    }

    private func superviseLiveProcess(at directory: URL) throws {
        let requestURL = directory.appendingPathComponent("request.json")
        let request: WendyLiveRequest
        do {
            let bytes = try Data(contentsOf: requestURL)
            // Credentials in arguments never survive dispatch to the real command.
            try FileManager.default.removeItem(at: requestURL)
            request = try JSONDecoder().decode(WendyLiveRequest.self, from: bytes)
        } catch {
            try? FileManager.default.removeItem(at: requestURL)
            throw error
        }
        guard request.timeoutSeconds.isFinite, request.timeoutSeconds > 0,
            request.terminationGraceSeconds.isFinite, request.terminationGraceSeconds >= 0,
            request.arguments.first?.hasPrefix("/") == true,
            wendy_prepare_supervisor() == 0
        else { throw SupervisionFailure() }

        var argv = request.arguments.map { strdup($0) }
        defer { for argument in argv { free(argument) } }
        guard argv.allSatisfy({ $0 != nil }) else { throw SupervisionFailure() }
        argv.append(nil)
        var pid: pid_t = -1
        let spawnError = wendy_live_spawn(&argv, request.controllingTTY ? 1 : 0, &pid)
        guard spawnError == 0 else {
            try JSONEncoder().encode(WendyLiveFailure(operation: "spawn", code: spawnError))
                .write(to: directory.appendingPathComponent("failure"), options: .atomic)
            throw SupervisionFailure()
        }

        if !request.controllingTTY {
            // Only the child owns the pipe endpoints now. Keeping either
            // output writer here hides EOF until the supervisor itself exits.
            close(STDIN_FILENO)
            close(STDOUT_FILENO)
            close(STDERR_FILENO)
        }

        let now = ContinuousClock.now
        let commandDeadline = now.advanced(by: .seconds(request.timeoutSeconds))
        let hardDeadline = commandDeadline.advanced(
            by: .seconds(request.terminationGraceSeconds + 2)
        )
        let cancelURL = directory.appendingPathComponent("cancel")
        let terminatePath = directory.appendingPathComponent("terminate").path
        var lastSequence: UInt64 = 0
        var terminationDeadline: ContinuousClock.Instant?
        var timedOut = false
        var controlFailed = false
        var intervenedBeforeExit = false
        var leaderInterruptDelivered = false
        var otherIntervention = false

        // Any failure publishing startup must still drain and reap this exact group.
        do {
            try JSONEncoder().encode(pid).write(
                to: directory.appendingPathComponent("started"),
                options: .atomic
            )
        } catch {
            try? Data().write(to: cancelURL)
            _ = try? finishOwnedGroup(pid: pid, deadline: .now, cancelPath: cancelURL.path)
            throw error
        }

        let receipt = try finishOwnedGroup(
            pid: pid,
            deadline: hardDeadline,
            cancelPath: cancelURL.path,
            tick: {
                let tickNow = ContinuousClock.now
                if tickNow >= commandDeadline { timedOut = true }
                if terminationDeadline == nil,
                    timedOut || access(terminatePath, F_OK) == 0 || controlFailed
                {
                    // The shared monitor has not observed leader exit yet. Any
                    // following exit is not evidence of pre-intervention behavior.
                    intervenedBeforeExit = true
                    otherIntervention = true
                    // The shared monitor still holds the leader unreaped here.
                    if kill(-pid, SIGTERM) != 0 && errno != ESRCH { controlFailed = true }
                    terminationDeadline = tickNow.advanced(
                        by: .seconds(request.terminationGraceSeconds)
                    )
                }
                if let terminationDeadline, tickNow >= terminationDeadline {
                    do { try Data().write(to: cancelURL) } catch { controlFailed = true }
                }
                for (file, group) in [("signal", false), ("group-interrupt", true)] {
                    let signalURL = directory.appendingPathComponent(file)
                    guard access(signalURL.path, F_OK) == 0 else { continue }
                    do {
                        let signal = try JSONDecoder().decode(
                            WendyLiveSignal.self,
                            from: Data(contentsOf: signalURL)
                        )
                        if signal.sequence > lastSequence {
                            lastSequence = signal.sequence
                            let error: Int32
                            if signal.number <= 0 || signal.number >= NSIG
                                || (group && signal.number != SIGINT)
                            {
                                error = EINVAL
                            } else {
                                intervenedBeforeExit = true
                                error = kill(group ? -pid : pid, signal.number) == 0 ? 0 : errno
                                if !group && signal.number == SIGINT && error == 0 {
                                    leaderInterruptDelivered = true
                                } else {
                                    otherIntervention = true
                                }
                            }
                            try JSONEncoder().encode(
                                WendyLiveSignalReceipt(sequence: signal.sequence, error: error)
                            )
                            .write(
                                to: directory.appendingPathComponent("signal-receipt"),
                                options: .atomic
                            )
                        }
                    } catch { controlFailed = true }
                }
            }
        )
        if controlFailed {
            try JSONEncoder().encode(WendyLiveFailure(operation: "control", code: EIO))
                .write(to: directory.appendingPathComponent("failure"), options: .atomic)
        }
        try JSONEncoder().encode(
            WendyOwnedExit(
                pid: receipt.pid,
                code: receipt.code,
                signal: receipt.signal,
                timedOut: timedOut || receipt.timedOut,
                descendantCleanupRequired: intervenedBeforeExit
                    ? nil : receipt.descendantCleanupRequired,
                // Reuse the monitor's pre-cleanup sample; this never upgrades
                // the separate strict natural-exit guarantee after a signal.
                descendantCleanupRequiredAfterLeaderInterrupt:
                    leaderInterruptDelivered && !otherIntervention && !controlFailed
                    && !timedOut && !receipt.timedOut && access(cancelURL.path, F_OK) != 0
                    ? receipt.descendantCleanupRequired : nil
            )
        ).write(to: directory.appendingPathComponent("exit"), options: .atomic)
    }
#endif
