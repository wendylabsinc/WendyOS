import Foundation

extension AppsCatalog {
    static let operation = "catalog"

    enum Failure: Error, Equatable { case ambiguousSelfPrincipal }

    init(from decoder: any Decoder) throws {
        let value = try decoder.container(keyedBy: CodingKeys.self)
        appCode = try value.decode(String.self, forKey: .appCode)
        app = try value.decodeIfPresent(App.self, forKey: .app)
        releases = try value.decodeIfPresent([Release].self, forKey: .releases)
        deployments = try value.decodeIfPresent(
            [AppsDeploymentSnapshot.Deployment].self,
            forKey: .deployments
        )
        bindings = try value.decodeIfPresent([Binding].self, forKey: .bindings)
        if appCode == "OK" {
            let rows = try value.decode([Principal].self, forKey: .selfPrincipals)
            // Go string equality is exact byte equality. Do not merge distinct
            // principal identifiers through Unicode canonical equivalence.
            let users = Set(
                rows.filter { $0.type == "BINDING_PRINCIPAL_TYPE_USER" && !$0.id.isEmpty }
                    .map { Data($0.id.utf8) }
            )
            guard users.count == 1, let user = users.first else {
                throw Failure.ambiguousSelfPrincipal
            }
            operatorId = String(decoding: user, as: UTF8.self)
        } else {
            // The deleted-app observation has no self-permissions read.
            operatorId = nil
        }
    }

    private struct Principal: Decodable {
        let type: String
        let id: String
    }

    private enum CodingKeys: String, CodingKey {
        case appCode, app, releases, deployments, bindings, selfPrincipals
    }
}
