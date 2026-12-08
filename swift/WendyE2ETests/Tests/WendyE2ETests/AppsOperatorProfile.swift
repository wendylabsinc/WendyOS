import Foundation

extension AppsOperatorProfile {
    enum Failure: Error, Equatable { case ambiguousSelfPrincipal, mismatchedUser }

    init(from decoder: any Decoder) throws {
        let value = try decoder.container(keyedBy: CodingKeys.self)
        let principals = try value.decode([AppsPublicUser.Principal].self, forKey: .selfPrincipals)
        guard let user = AppsPublicUser.unique(principals) else {
            throw Failure.ambiguousSelfPrincipal
        }
        let observedUser = try value.decode(String.self, forKey: .userId)
        guard Data(user.utf8) == Data(observedUser.utf8) else { throw Failure.mismatchedUser }
        operatorId = user
        matchesExpectedEmail = try value.decode(Bool.self, forKey: .matchesExpectedEmail)
        let selected = Data(try value.decode(String.self, forKey: .principal).utf8)
        let keys = try value.decode([Key].self, forKey: .recipientKeys)
        // Match the prior Go row count, including repeated rows; identifiers
        // use exact byte equality, not Unicode canonical equivalence.
        registeredKeyCount =
            keys.filter {
                $0.hasRegistration && Data($0.principal.utf8) == selected
            }.count
    }

    private struct Key: Decodable {
        let principal: String
        let hasRegistration: Bool
    }
    private enum CodingKeys: String, CodingKey {
        case selfPrincipals, userId, principal, matchesExpectedEmail, recipientKeys
    }
}
