enum VPNHostConfiguration {
    static func string(_ pointer: UnsafeMutablePointer<CChar>?) -> String {
        pointer.map { String(cString: $0) } ?? ""
    }

    static func check(_ status: WDStatus) throws {
        if let message = status.message {
            throw WendyError(message: String(cString: message), code: status.error_code, remedy: status.remedy)
        }
    }

    static func finish(_ result: UnsafeMutablePointer<WDStatus>?) throws {
        guard let result else { throw WendyError(message: "Missing operation result.") }
        defer { WDStatusFree(result) }
        try check(result.pointee)
    }

    static func read(_ result: UnsafeMutablePointer<WDVPNResult>?) throws -> VPNConfiguration {
        guard let result else { throw WendyError(message: "Missing VPN result.") }
        defer { WDVPNFree(result) }
        try check(result.pointee.status)
        let config = result.pointee.config
        let routes = UnsafeBufferPointer(start: config.routes, count: config.route_count).map {
            VPNRoute(selector: string($0.selector), name: string($0.name), address: string($0.address), host: string($0.host))
        }
        let internetAddress = string(config.internet_address4)
        let internet = internetAddress.isEmpty ? nil : VPNInternetConfiguration(
            address4: internetAddress, address6: string(config.internet_address6), mtu: Int(config.internet_mtu)
        )
        return VPNConfiguration(endpoint: string(config.endpoint), token: string(config.token), routes: routes,
                                internet: internet, bootstrapDirectory: string(config.bootstrap_directory), gateway: string(config.gateway))
    }
}
