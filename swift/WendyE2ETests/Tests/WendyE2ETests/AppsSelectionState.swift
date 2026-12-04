import Foundation
import WendyE2ETesting

/// Acceptance counts come from scoped rows after both paged reads finish, not
/// from adapter-provided totals. No configuration, credentials or key material
/// are needed in this observation.
struct AppsSelectionState: Sendable {
    static let operation = "selection-state-raw"

    let deploymentCount: Int
    let assignmentCount: Int

    enum Failure: Error, Equatable {
        case timedOut, wrongScope, invalidDeploymentPage, incompleteDeployments
        case invalidDevicePage, incompleteDevices
    }

    static func read(
        _ result: WendyE2EShellResult,
        organization: String,
        app: String
    ) throws -> Self {
        try result.requireSuccess()
        guard !result.timedOut else { throw Failure.timedOut }
        return try Self(
            evidence: JSONDecoder().decode(Evidence.self, from: Data(result.stdout.utf8)),
            organization: organization,
            app: app
        )
    }

    private init(evidence: Evidence, organization: String, app: String) throws {
        guard !organization.isEmpty, !app.isEmpty,
            evidence.organizationId == organization, evidence.appId == app
        else { throw Failure.wrongScope }
        guard !evidence.deploymentPages.isEmpty else { throw Failure.incompleteDeployments }
        var offset = 0
        var advertisedTotal: Int?
        for (index, page) in evidence.deploymentPages.enumerated() {
            guard page.offset == offset, page.limit > 0, page.includeRemoved else {
                throw Failure.invalidDeploymentPage
            }
            var count = 0
            for frame in page.frames {
                guard frame.total >= 0,
                    advertisedTotal == nil || advertisedTotal == frame.total
                else { throw Failure.invalidDeploymentPage }
                advertisedTotal = frame.total
                for row in frame.deployments {
                    guard !row.id.isEmpty, row.organizationId == organization, row.appId == app
                    else { throw Failure.wrongScope }
                    count += 1
                }
            }
            guard count <= page.limit else { throw Failure.invalidDeploymentPage }
            offset += count
            let total = advertisedTotal ?? 0  // An empty, successfully completed first stream.
            guard offset <= total else { throw Failure.invalidDeploymentPage }
            let last = index == evidence.deploymentPages.count - 1
            if offset < total {
                guard count > 0, !last else { throw Failure.incompleteDeployments }
            } else {
                guard last else { throw Failure.invalidDeploymentPage }
            }
        }
        deploymentCount = offset

        guard !evidence.devicePages.isEmpty else { throw Failure.incompleteDevices }
        var token = ""
        var seen = Set<String>()
        var assignments = 0
        for (index, page) in evidence.devicePages.enumerated() {
            guard page.pageToken == token, seen.insert(token).inserted else {
                throw Failure.invalidDevicePage
            }
            for row in page.rows {
                guard !row.assetId.isEmpty, row.appId == app else { throw Failure.wrongScope }
                assignments += 1
            }
            let last = index == evidence.devicePages.count - 1
            if page.nextPageToken.isEmpty {
                guard last else { throw Failure.invalidDevicePage }
            } else {
                guard !seen.contains(page.nextPageToken) else { throw Failure.invalidDevicePage }
                guard !last else { throw Failure.incompleteDevices }
            }
            token = page.nextPageToken
        }
        assignmentCount = assignments
    }

    private struct Evidence: Decodable {
        let organizationId: String
        let appId: String
        let deploymentPages: [DeploymentPage]
        let devicePages: [DevicePage]
    }

    private struct DeploymentPage: Decodable {
        let offset: Int
        let limit: Int
        let includeRemoved: Bool
        let frames: [Frame]
    }

    private struct Frame: Decodable {
        let total: Int
        let deployments: [Deployment]
    }

    private struct Deployment: Decodable {
        let id: String
        let organizationId: String
        let appId: String
    }

    private struct DevicePage: Decodable {
        let pageToken: String
        let nextPageToken: String
        let rows: [Device]
    }

    private struct Device: Decodable {
        let assetId: String
        let appId: String
    }
}

extension AppsDeploymentFixture {
    func selectionState(_ cli: WendyE2ESession) async throws -> AppsSelectionState {
        let result = try await command(cli, observerCommand(AppsSelectionState.operation))
        return try AppsSelectionState.read(result, organization: tenant, app: app)
    }
}
