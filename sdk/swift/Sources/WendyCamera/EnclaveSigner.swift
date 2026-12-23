import CryptoKit
import Foundation
import LocalAuthentication
import Security
import WendyNative

// The callbacks contain no borrowed Swift state. A connection may still
// need the same signing identity after its account handle is released.
enum EnclaveSigner {
    static var isAvailable: Bool {
        #if targetEnvironment(simulator)
        return false
        #else
        if #available(macOS 26, iOS 26, *) { return SecureEnclave.isAvailable }
        return false
        #endif
    }

    // Status values form part of WendySignerProvider's C contract.
    private enum Status: Int32 {
        case success = 0, failed, unsupported, locked, cancelled, invalidated
    }

    private static func perform(_ action: () throws -> Status) -> Int32 {
        do { return try action().rawValue }
        catch {
            let failure = error as NSError
            if failure.domain == NSOSStatusErrorDomain {
                switch failure.code {
                case Int(errSecUnimplemented), Int(errSecNotAvailable): return Status.unsupported.rawValue
                case Int(errSecInteractionNotAllowed), Int(errSecAuthFailed): return Status.locked.rawValue
                case Int(errSecUserCanceled): return Status.cancelled.rawValue
                case Int(errSecItemNotFound), Int(errSecDecode): return Status.invalidated.rawValue
                default: break
                }
            }
            if let cryptoError = error as? CryptoKitError {
                switch cryptoError {
                case .unwrapFailure, .incorrectKeySize, .authenticationFailure: return Status.invalidated.rawValue
                default: break
                }
            }
            return Status.failed.rawValue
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
                guard let reference, let length else { return Status.failed.rawValue }
                reference.pointee = nil
                length.pointee = 0
                guard #available(macOS 26, iOS 26, *), EnclaveSigner.isAvailable else { return Status.unsupported.rawValue }
                return EnclaveSigner.perform {
                    let key = try SecureEnclave.MLDSA65.PrivateKey(authenticationContext: EnclaveSigner.silentContext())
                    let token = key.dataRepresentation
                    let publicBytes = key.publicKey.rawRepresentation
                    guard let output, capacity == publicBytes.count,
                          !token.isEmpty, token.count <= 128 << 10, let bytes = malloc(token.count) else { return .failed }
                    publicBytes.copyBytes(to: output.assumingMemoryBound(to: UInt8.self), count: capacity)
                    token.copyBytes(to: bytes.assumingMemoryBound(to: UInt8.self), count: token.count)
                    reference.pointee = bytes
                    length.pointee = token.count
                    return .success
                }
            },
            restore: { reference, length, output, capacity in
                guard #available(macOS 26, iOS 26, *), EnclaveSigner.isAvailable else { return Status.unsupported.rawValue }
                guard let reference, length > 0, length <= 128 << 10 else { return Status.invalidated.rawValue }
                return EnclaveSigner.perform {
                    let key = try SecureEnclave.MLDSA65.PrivateKey(
                        dataRepresentation: Data(bytes: reference, count: length), authenticationContext: EnclaveSigner.silentContext())
                    let bytes = key.publicKey.rawRepresentation
                    guard let output, capacity == bytes.count else { return .failed }
                    bytes.copyBytes(to: output.assumingMemoryBound(to: UInt8.self), count: capacity)
                    return .success
                }
            },
            sign: { reference, length, message, count, output, capacity in
                guard #available(macOS 26, iOS 26, *), EnclaveSigner.isAvailable else { return Status.unsupported.rawValue }
                guard let reference, length > 0, length <= 128 << 10 else { return Status.invalidated.rawValue }
                guard count >= 0, count == 0 || message != nil else { return Status.failed.rawValue }
                return EnclaveSigner.perform {
                    let key = try SecureEnclave.MLDSA65.PrivateKey(
                        dataRepresentation: Data(bytes: reference, count: length), authenticationContext: EnclaveSigner.silentContext())
                    let input = message.map { Data(bytes: $0, count: count) } ?? Data()
                    let bytes = try key.signature(for: input)
                    guard let output, capacity == bytes.count else { return .failed }
                    bytes.copyBytes(to: output.assumingMemoryBound(to: UInt8.self), count: capacity)
                    return .success
                }
            })
    }
}
