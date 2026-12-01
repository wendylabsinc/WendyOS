import Foundation
import Testing

/// Route, lifecycle and metadata checks have already succeeded in the driver.
/// Keep only the independently confirmed missing Cloud organization in the marker.
enum DevCloudInfoAssertions {
    private struct Organization: Decodable {
        let id: String
        let name: String?
    }

    private struct CloudOrganization: Decodable {
        let organizationPresent: Bool
        let organization: Organization?
    }

    private struct Report: Decodable {
        let tenant: String
        let directOrganization: Organization
        let cloudReadCommands: Int
        let devicePortsDeniedForCLI: Bool
        let cloudOrganizations: [CloudOrganization]
    }

    static func check(_ data: Data) throws {
        let object = try #require(JSONSerialization.jsonObject(with: data) as? [String: Any])
        let observations = try #require(object["cloudOrganizations"] as? [[String: Any]])
        for observation in observations {
            try #require(Set(observation.keys) == ["organizationPresent", "organization"])
        }
        let report = try JSONDecoder().decode(Report.self, from: data)
        let tenant = "45daaa8d-c04a-44b7-929e-b70aa6c124b9"
        try #require(report.tenant == tenant)
        try #require(report.directOrganization.id == tenant)
        try #require(report.cloudReadCommands == 2)
        try #require(report.devicePortsDeniedForCLI)
        try #require(report.cloudOrganizations.count == 2)
        for read in report.cloudOrganizations {
            if let organization = read.organization {
                try #require(read.organizationPresent)
                try #require(organization.id == tenant)
            }
        }
        withKnownIssue(
            "[WDY-4407 — CLI device info loses enrolled organization over Cloud relay](https://linear.app/wendylabsinc/issue/WDY-4407/cli-device-info-loses-enrolled-organization-over-cloud-relay)",
            isIntermittent: false
        ) {
            for read in report.cloudOrganizations {
                #expect(read.organization != nil)
            }
        }
    }
}
