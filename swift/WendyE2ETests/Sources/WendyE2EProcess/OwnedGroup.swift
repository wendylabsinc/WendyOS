import Foundation

#if os(Linux) || os(macOS)
    import CWendyProcess
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif
    import WendyE2ETesting

    struct SupervisionFailure: Error, CustomStringConvertible {
        let line: Int
        let number: Int32
        let file: String
        init(file: String = #fileID, line: Int = #line) {
            self.file = file
            self.line = line
            self.number = errno
        }
        var description: String {
            "Process supervision failed at \(file):\(line) (errno \(number))"
        }
    }

    func finishOwnedGroup(
        pid: pid_t,
        deadline: ContinuousClock.Instant,
        cancelPath: String,
        tick: () -> Void = {}
    ) throws -> WendyOwnedExit {
        let supervisorParent = getppid()
        var timedOut = false
        var observationFailed = false
        var observedLeaderExit = false
        while true {
            let exited = wendy_leader_exited(pid)
            if exited != 0 {
                observationFailed = exited < 0
                observedLeaderExit = exited == 1
                break
            }
            tick()
            if access(cancelPath, F_OK) == 0 || SuiteLease.revoked || getppid() != supervisorParent
                || getppid() == 1
            {
                break
            }
            if ContinuousClock.now >= deadline {
                timedOut = true
                break
            }
            usleep(10_000)
        }

        // Take the fact before killing/reaping anything, with the direct leader
        // still pinned. Failure to observe does not weaken existing cleanup.
        let descendants = observedLeaderExit ? wendy_group_descendants(pid) : -1
        let descendantCleanupRequired: Bool? = descendants < 0 ? nil : descendants > 0

        // Even a normally exited leader can leave descendants holding output pipes.
        // Signal only while its unreaped PID still reserves the process group ID.
        if kill(-pid, SIGKILL) != 0 && errno != ESRCH {
            #if os(macOS)
                // Darwin returns EPERM when the only member is the already-exited leader.
                // Confirm that observation before reaping; still require group absence below.
                guard errno == EPERM && wendy_leader_exited(pid) == 1 else {
                    throw SupervisionFailure()
                }
            #else
                throw SupervisionFailure()
            #endif
        }
        var status: Int32 = 0
        let drainDeadline = ContinuousClock.now.advanced(by: .seconds(2))
        while true {
            let waited = waitpid(pid, &status, WNOHANG)
            if waited == pid { break }
            guard waited == 0 || errno == EINTR, ContinuousClock.now < drainDeadline else {
                throw SupervisionFailure()
            }
            usleep(10_000)
        }
        while true {
            var ignored: Int32 = 0
            let child = waitpid(-pid, &ignored, WNOHANG)
            if child > 0 || (child < 0 && errno == EINTR) { continue }
            guard child == 0 || errno == ECHILD else { throw SupervisionFailure() }
            if child < 0 && kill(-pid, 0) != 0 && errno == ESRCH { break }
            guard ContinuousClock.now < drainDeadline else { throw SupervisionFailure() }
            usleep(10_000)
        }
        guard !observationFailed && !SuiteLease.revoked else { throw SupervisionFailure() }
        return WendyOwnedExit(
            pid: pid,
            code: wendy_exit_code(status),
            signal: wendy_exit_signal(status),
            timedOut: timedOut,
            descendantCleanupRequired: descendantCleanupRequired
        )
    }
#endif
