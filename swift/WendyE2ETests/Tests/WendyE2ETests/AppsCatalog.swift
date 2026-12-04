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
            let rows = try value.decode([AppsPublicUser.Principal].self, forKey: .selfPrincipals)
            guard let user = AppsPublicUser.unique(rows) else { throw Failure.ambiguousSelfPrincipal }
            operatorId = user
        } else {
            // The deleted-app observation has no self-permissions read.
            operatorId = nil
        }
    }

    private enum CodingKeys: String, CodingKey {
        case appCode, app, releases, deployments, bindings, selfPrincipals
    }
}
