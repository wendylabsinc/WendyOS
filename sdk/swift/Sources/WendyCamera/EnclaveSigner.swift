import CryptoKit
import Foundation
import LocalAuthentication
import Security
#if WENDY_SDK
internal import CWendyHost
#else
internal import WendyNative
#endif

// The callbacks contain no borrowed Swift state. A connection may still
// need the same signing identity after its account handle is released.
enum EnclaveSigner {
    // Xcode 16 can still build the SDK for older deployment targets.
    #if compiler(>=6.2) && !targetEnvironment(simulator)
    static var isAvailable: Bool {
        if #available(macOS 26, iOS 26, *) { return SecureEnclave.isAvailable }
        return false
    }

    private static func perform(_ action: () throws -> Int32) -> Int32 {
        do { return try action() }
        catch {
            let failure = error as NSError
            if failure.domain == NSOSStatusErrorDomain {
                switch failure.code {
                case Int(errSecUnimplemented), Int(errSecNotAvailable): return WENDY_SIGNER_UNSUPPORTED
                case Int(errSecInteractionNotAllowed), Int(errSecAuthFailed): return WENDY_SIGNER_LOCKED
                case Int(errSecUserCanceled): return WENDY_SIGNER_CANCELLED
                case Int(errSecItemNotFound), Int(errSecDecode): return WENDY_SIGNER_INVALIDATED
                default: break
                }
            }
            if let cryptoError = error as? CryptoKitError {
                switch cryptoError {
                case .unwrapFailure, .incorrectKeySize, .authenticationFailure: return WENDY_SIGNER_INVALIDATED
                default: break
                }
            }
            return WENDY_SIGNER_FAILED
        }
    }

    // Unlock policy belongs to the credential store. Connection work, including
    // background renewal, must never initiate an authentication prompt.
    private static func silentContext() -> LAContext {
        let context = LAContext()
        context.interactionNotAllowed = true
        return context
    }

    static func callbacks() -> WendySignerProvider {
        WendySignerProvider(
            create: { reference, length, output, capacity in
                guard let reference, let length else { return WENDY_SIGNER_FAILED }
                reference.pointee = nil
                length.pointee = 0
                guard #available(macOS 26, iOS 26, *), EnclaveSigner.isAvailable else { return WENDY_SIGNER_UNSUPPORTED }
                return EnclaveSigner.perform {
                    let key = try SecureEnclave.MLDSA65.PrivateKey(authenticationContext: EnclaveSigner.silentContext())
                    let token = key.dataRepresentation
                    let publicBytes = key.publicKey.rawRepresentation
                    guard let output, capacity == publicBytes.count,
                          !token.isEmpty, token.count <= 128 << 10, let bytes = malloc(token.count) else { return WENDY_SIGNER_FAILED }
                    publicBytes.copyBytes(to: output.assumingMemoryBound(to: UInt8.self), count: capacity)
                    token.copyBytes(to: bytes.assumingMemoryBound(to: UInt8.self), count: token.count)
                    reference.pointee = bytes
                    length.pointee = token.count
                    return WENDY_SIGNER_SUCCESS
                }
            },
            restore: { reference, length, output, capacity in
                guard #available(macOS 26, iOS 26, *), EnclaveSigner.isAvailable else { return WENDY_SIGNER_UNSUPPORTED }
                guard let reference, length > 0, length <= 128 << 10 else { return WENDY_SIGNER_INVALIDATED }
                return EnclaveSigner.perform {
                    let key = try SecureEnclave.MLDSA65.PrivateKey(
                        dataRepresentation: Data(bytes: reference, count: length), authenticationContext: EnclaveSigner.silentContext())
                    let bytes = key.publicKey.rawRepresentation
                    guard let output, capacity == bytes.count else { return WENDY_SIGNER_FAILED }
                    bytes.copyBytes(to: output.assumingMemoryBound(to: UInt8.self), count: capacity)
                    return WENDY_SIGNER_SUCCESS
                }
            },
            sign: { reference, length, message, count, output, capacity in
                guard #available(macOS 26, iOS 26, *), EnclaveSigner.isAvailable else { return WENDY_SIGNER_UNSUPPORTED }
                guard let reference, length > 0, length <= 128 << 10 else { return WENDY_SIGNER_INVALIDATED }
                guard count >= 0, count == 0 || message != nil else { return WENDY_SIGNER_FAILED }
                return EnclaveSigner.perform {
                    let key = try SecureEnclave.MLDSA65.PrivateKey(
                        dataRepresentation: Data(bytes: reference, count: length), authenticationContext: EnclaveSigner.silentContext())
                    let input = message.map { Data(bytes: $0, count: count) } ?? Data()
                    let bytes = try key.signature(for: input)
                    guard let output, capacity == bytes.count else { return WENDY_SIGNER_FAILED }
                    bytes.copyBytes(to: output.assumingMemoryBound(to: UInt8.self), count: capacity)
                    return WENDY_SIGNER_SUCCESS
                }
            })
    }
    #else
    static var isAvailable: Bool { false }
    static func callbacks() -> WendySignerProvider { WendySignerProvider() }
    #endif
}
