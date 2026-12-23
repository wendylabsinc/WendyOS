package dev.wendy.camera

import android.app.Activity
import android.content.Context
import android.hardware.biometrics.BiometricManager
import android.hardware.biometrics.BiometricManager.Authenticators
import android.hardware.biometrics.BiometricPrompt
import android.os.CancellationSignal
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyPermanentlyInvalidatedException
import android.security.keystore.KeyProperties
import android.util.AtomicFile
import androidx.annotation.RequiresApi
import java.io.File
import java.io.FileNotFoundException
import java.security.KeyStore
import java.security.MessageDigest
import java.security.SecureRandom
import java.util.Base64
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec
import kotlin.coroutines.resume
import kotlin.coroutines.resumeWithException
import kotlinx.coroutines.suspendCancellableCoroutine

// Authenticate one wrapping operation per unlock. Silent token rotation can then
// replace the record atomically without asking for another biometric operation.
@RequiresApi(30)
internal class AndroidVault(
    private val context: Context,
    settings: AccountSettings,
    slot: String,
    private val policy: UnlockPolicy,
) {
    private val id = MessageDigest.getInstance("SHA-256").digest(
        (settings.encode().toString() + "\u0000" + policy.name + "\u0000" + slot).toByteArray()
    )
    private val alias = "dev.wendy.camera.protected.v1." + Base64.getUrlEncoder().encodeToString(id)
    private val wrapping by lazy { AtomicFile(File(context.noBackupFilesDir, "$alias.key")) }
    private val record by lazy { AtomicFile(File(context.noBackupFilesDir, "$alias.login")) }
    private val biometricOnly = policy == UnlockPolicy.CURRENT_BIOMETRICS
    private val authenticators = Authenticators.BIOMETRIC_STRONG or
        if (biometricOnly) 0 else Authenticators.DEVICE_CREDENTIAL

    internal class Prepared(val cipher: Cipher, val wrapped: ByteArray?)

    private fun createKey(): SecretKey {
        val allowed = KeyProperties.AUTH_BIOMETRIC_STRONG or
            if (biometricOnly) 0 else KeyProperties.AUTH_DEVICE_CREDENTIAL
        val spec = KeyGenParameterSpec.Builder(
            alias, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT,
        ).setBlockModes(KeyProperties.BLOCK_MODE_GCM)
            .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
            .setKeySize(256)
            .setUserAuthenticationRequired(true)
            .setUserAuthenticationParameters(0, allowed)
            .setInvalidatedByBiometricEnrollment(biometricOnly)
            .build()
        return KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore").run {
            init(spec)
            generateKey()
        }
    }

    fun prepare(): Prepared = storage {
        val wrapped = wrapping.readRecord()
        if (wrapped == null && record.readRecord() != null) throw UnlockException(UnlockFailure.INVALIDATED)
        val keys = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        val existing = keys.getKey(alias, null) as? SecretKey
        if (existing == null && wrapped != null) throw UnlockException(UnlockFailure.INVALIDATED)
        val manager = context.getSystemService(BiometricManager::class.java)
        if (manager.canAuthenticate(authenticators) != BiometricManager.BIOMETRIC_SUCCESS) {
            if (existing != null) prepareCipher(existing, wrapped) // Detect enrollment invalidation first.
            throw UnlockException(UnlockFailure.UNAVAILABLE)
        }
        Prepared(prepareCipher(existing ?: createKey(), wrapped), wrapped)
    }

    private fun prepareCipher(key: SecretKey, wrapped: ByteArray?): Cipher =
        Cipher.getInstance("AES/GCM/NoPadding").apply {
            if (wrapped == null) {
                init(Cipher.ENCRYPT_MODE, key)
                check(iv.size == 12)
            } else {
                require(wrapped.size == 12 + 32 + 16)
                init(Cipher.DECRYPT_MODE, key, GCMParameterSpec(128, wrapped, 0, 12))
            }
        }

    suspend fun authenticate(activity: Activity, title: CharSequence, prepared: Prepared) =
        suspendCancellableCoroutine { result ->
            val signal = CancellationSignal()
            result.invokeOnCancellation { signal.cancel() }
            fun reject(reason: UnlockFailure) {
                if (result.isActive) result.resumeWithException(UnlockException(reason))
            }
            val callback = object : BiometricPrompt.AuthenticationCallback() {
                override fun onAuthenticationSucceeded(auth: BiometricPrompt.AuthenticationResult) {
                    if (auth.cryptoObject?.cipher !== prepared.cipher) reject(UnlockFailure.LOCKED)
                    else if (result.isActive) result.resume(Unit)
                }

                override fun onAuthenticationError(code: Int, message: CharSequence) {
                    reject(when (code) {
                        BiometricPrompt.BIOMETRIC_ERROR_USER_CANCELED,
                        BiometricPrompt.BIOMETRIC_ERROR_CANCELED -> UnlockFailure.CANCELLED
                        BiometricPrompt.BIOMETRIC_ERROR_LOCKOUT,
                        BiometricPrompt.BIOMETRIC_ERROR_LOCKOUT_PERMANENT -> UnlockFailure.LOCKED
                        else -> UnlockFailure.UNAVAILABLE
                    })
                }
            }
            try {
                val builder = BiometricPrompt.Builder(activity)
                    .setTitle(title)
                    .setAllowedAuthenticators(authenticators)
                if (biometricOnly) {
                    builder.setNegativeButton(activity.getString(android.R.string.cancel), activity.mainExecutor) {
                        _, _ -> reject(UnlockFailure.CANCELLED)
                    }
                }
                builder.build().authenticate(
                    BiometricPrompt.CryptoObject(prepared.cipher), signal, activity.mainExecutor, callback
                )
            } catch (_: RuntimeException) {
                reject(UnlockFailure.UNAVAILABLE)
            }
        }

    fun open(prepared: Prepared, owner: UnlockStore, lifetime: Long) = storage {
        val cipher = prepared.cipher
        cipher.updateAAD(id)
        val wrapped = prepared.wrapped
        val key = if (wrapped == null) ByteArray(32).also { SecureRandom().nextBytes(it) }
            else cipher.doFinal(wrapped, 12, wrapped.size - 12)
        try {
            if (wrapped == null) wrapping.commit(cipher.iv + cipher.doFinal(key))
            val unlocked = UnlockedRecord(record, id, key)
            owner.activate(unlocked, lifetime, unlocked::wipe)
        } catch (failure: Exception) {
            key.fill(0)
            throw failure
        }
    }

    private inline fun <T> storage(block: () -> T): T = try {
        block()
    } catch (failure: UnlockException) {
        throw failure
    } catch (failure: KeyPermanentlyInvalidatedException) {
        throw UnlockException(UnlockFailure.INVALIDATED)
    } catch (_: Exception) {
        throw UnlockException(UnlockFailure.STORAGE)
    }
}

internal class UnlockedRecord(
    private val file: AtomicFile,
    private val id: ByteArray,
    private var key: ByteArray?,
) : CredentialStore {
    @Synchronized fun wipe() {
        key?.fill(0)
        key = null
    }

    @Synchronized private fun secret() = SecretKeySpec(checkNotNull(key), "AES")

    override fun load(): ByteArray? {
        val secret = secret()
        val raw = file.readRecord() ?: return null
        require(raw.size > 12 + 16)
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.DECRYPT_MODE, secret, GCMParameterSpec(128, raw, 0, 12))
        cipher.updateAAD(id)
        return cipher.doFinal(raw, 12, raw.size - 12)
    }

    override fun save(record: ByteArray) {
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.ENCRYPT_MODE, secret())
        check(cipher.iv.size == 12)
        cipher.updateAAD(id)
        file.commit(cipher.iv + cipher.doFinal(record))
    }

    override fun clear() {
        synchronized(this) { checkNotNull(key) }
        file.delete()
        check(file.readRecord() == null)
    }
}

internal fun AtomicFile.readRecord(): ByteArray? = try {
    readFully()
} catch (missing: FileNotFoundException) {
    if (baseFile.exists()) throw missing
    null
}

internal fun AtomicFile.commit(data: ByteArray) {
    val out = startWrite()
    try {
        out.write(data)
        finishWrite(out)
    } catch (failure: Exception) {
        failWrite(out)
        throw failure
    }
    check(readFully().contentEquals(data))
}
