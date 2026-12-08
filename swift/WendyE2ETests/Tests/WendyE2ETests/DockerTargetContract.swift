import Foundation

/// Fields read from the real Docker daemon for the finite local-target journey.
enum DockerTargetContract {
    static let base =
        "python:3.11-slim@sha256:94c50be2dc994b873b55bc123e95e6dbade08095b3dfd790f51c34de3f08cbb7"
    static let label = "sh.wendy.e2e.docker-owner"

    struct Config: Decodable {
        let User: String?
        let Labels: [String: String]?
        let Entrypoint: [String]?
        let Cmd: [String]?
        let WorkingDir: String?
        let Image: String?
    }

    struct Image: Decodable {
        struct Filesystem: Decodable { let Layers: [String] }
        let Id: String
        let Os: String
        let Architecture: String
        let Config: Config
        let RootFS: Filesystem

        func requireTarget(app: String, base: Image) throws {
            guard Os == "linux", Architecture == "arm64", Config.WorkingDir == "/app",
                Config.Labels?[label] == app, Config.Entrypoint == ["python3", "-u", "main.py"],
                (Config.Cmd ?? []).isEmpty, !base.RootFS.Layers.isEmpty,
                RootFS.Layers.starts(with: base.RootFS.Layers)
            else {
                throw AppTerminalError(
                    "Built image has unexpected platform, base layers or app configuration"
                )
            }
        }
    }

    struct Container: Decodable {
        struct StateFields: Decodable {
            let Status: String
            let Running: Bool
            let ExitCode: Int
            let OOMKilled: Bool
            let Error: String
            let FinishedAt: String
        }
        let Id: String
        let Name: String
        let Image: String
        let Config: Config
        let Path: String
        let Args: [String]
        let State: StateFields
        let RestartCount: Int

        func requireOwner(
            app: String,
            name: String,
            label: String = DockerTargetContract.label
        ) throws {
            guard Name == "/" + name, Config.Labels?[label] == app,
                name != app || Config.Labels?["wendy.managed"] == "true"
            else { throw AppTerminalError("Docker container ownership mismatch for " + name) }
        }

        func requireFinished(app: String, imageID: String) throws {
            try requireOwner(app: app, name: app)
            guard Image == imageID, Config.Image == app + ":latest", Path == "python3",
                Args == ["-u", "main.py"], State.Status == "exited", !State.Running,
                State.ExitCode == 0, !State.OOMKilled, State.Error.isEmpty,
                !State.FinishedAt.isEmpty, RestartCount == 0
            else { throw AppTerminalError("Finite container image, command or exit state differs") }
        }
    }

    static func requireReplacement(
        oldContainer: String,
        oldImage: String,
        container: String,
        image: String,
        existing: Set<String>
    ) throws {
        guard oldContainer != container, oldImage != image, !existing.contains(oldContainer)
        else { throw AppTerminalError("Previous app container or image was reused") }
    }

    struct Sentinel: Equatable {
        let id: String
        let image: String
        let state: Data

        init(id: String, image: String, state: [String: Any]) throws {
            self.id = id
            self.image = image
            self.state = try JSONSerialization.data(withJSONObject: state, options: .sortedKeys)
        }
    }

    static func source(app: String, revision: String) -> Data {
        Data(
            """
            import sys
            print('\(app):stdout:\(revision):one', flush=True)
            print('\(app):stderr:\(revision)', file=sys.stderr, flush=True)
            print('\(app):stdout:\(revision):two', flush=True)

            """.utf8
        )
    }

    static func requireStreams(
        stdout: String,
        stderr: String,
        app: String,
        revision: String,
        cli: Bool
    ) throws {
        func applicationOutput(_ text: String) -> [UInt8] {
            let bytes = Array(text.utf8)
            guard cli else { return bytes }
            // Keep each original line terminator. A missing LF or an extra CR is observable.
            var result: [UInt8] = []
            var start = bytes.startIndex
            let prefix = (app + ":").utf8
            while start < bytes.endIndex {
                let end = bytes[start...].firstIndex(of: 10).map { $0 + 1 } ?? bytes.endIndex
                let line = bytes[start..<end]
                if line.starts(with: prefix) { result.append(contentsOf: line) }
                start = end
            }
            return result
        }
        let out = "\(app):stdout:\(revision):one\n\(app):stdout:\(revision):two\n"
        let err = "\(app):stderr:\(revision)\n"
        guard applicationOutput(stdout).elementsEqual(out.utf8),
            applicationOutput(stderr).elementsEqual(err.utf8)
        else {
            throw AppTerminalError("Incorrect application output or stream routing for " + revision)
        }
    }
}
