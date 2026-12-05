import Foundation
import Testing
import WendyE2ETesting

struct DevCloudEnrollmentInventoryControls {
    @Test func relatesIssuanceToIndependentRosterReads() throws {
        let tenant = "45daaa8d-c04a-44b7-929e-b70aa6c124b9"
        let endpoint = "api.dev.wendy.sh:443"
        let name = "e2e-dev-linux-unique"
        let existing = "11111111-2222-4333-8444-555555555555"
        let device = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
        let asset = "11111111-bbbb-4ccc-8ddd-eeeeeeeeeeee"
        let neighbor = ["name": "neighbor", "id": existing]
        let before = try DevEnrollmentAsset.beforeEnrollment([neighbor], name: name)
        let principal = "spiffe://wendy.sh/tenant/\(tenant)/device/\(device)"
        func issuance(_ id: String) throws -> DevEnrollmentAsset {
            try DevEnrollmentAsset(
                issued: "Device enrolled (name: \(name), identity: \(principal), asset: \(id)).",
                name: name,
                tenant: tenant,
                endpoint: endpoint,
                existingAssetIDs: before
            )
        }
        let issued = try issuance(asset)
        let row = [
            "name": name, "id": asset, "pkiDeviceName": device,
            "selector": "cloud://\(endpoint)/tenant/\(tenant)/asset/\(asset)",
        ]
        #expect(try issued.selected(in: [neighbor, row]) == row)
        try issued.requireRetired(from: [neighbor])

        #expect(throws: DevEnrollmentAsset.Mismatch.self) {
            try DevEnrollmentAsset.beforeEnrollment([neighbor, row], name: name)
        }
        #expect(throws: DevEnrollmentAsset.Mismatch.self) {
            try DevEnrollmentAsset.beforeEnrollment([["name": "missing id"]], name: name)
        }
        #expect(throws: DevEnrollmentAsset.Mismatch.self) { try issuance(existing) }
        #expect(throws: DevEnrollmentAsset.Mismatch.self) { try issued.selected(in: [row, row]) }
        #expect(throws: DevEnrollmentAsset.Mismatch.self) { try issued.selected(in: [neighbor]) }
        for changed in [
            ["pkiDeviceName": existing], ["id": existing], ["selector": "cloud://other"],
        ] {
            #expect(throws: DevEnrollmentAsset.Mismatch.self) {
                try issued.selected(in: [row.merging(changed) { _, value in value }])
            }
        }
        for remaining in [["name": name, "id": existing], ["name": "renamed", "id": asset]] {
            #expect(throws: DevEnrollmentAsset.Mismatch.self) {
                try issued.requireRetired(from: [remaining])
            }
        }
    }
}
