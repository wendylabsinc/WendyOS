import Foundation

/// Public self-permission identifiers only, never credential/config objects.
enum AppsPublicUser {
    struct Principal: Decodable, Sendable {
        let type: String
        let id: String
    }

    static func unique(_ principals: [Principal]) -> String? {
        let users = Set(
            principals.filter { $0.type == "BINDING_PRINCIPAL_TYPE_USER" && !$0.id.isEmpty }
                .map { Data($0.id.utf8) }
        )
        guard users.count == 1, let user = users.first else { return nil }
        return String(decoding: user, as: UTF8.self)
    }
}
