package dev.wendy.android

import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import java.security.KeyStore
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

/**
 * Protects the native host's files under noBackupFilesDir. Only Android Keystore
 * holds the key. The foreground app and VPN service share one application UID
 * and process, and neither operation needs to present an authentication prompt.
 */
internal object ProfileVault {
    private const val ALIAS = "dev.wendy.host.profile.v1"
    private const val IV_BYTES = 12
    private const val TAG_BITS = 128

    // Serialize first use across all profile files. Concurrent key generators
    // targeting one alias would replace each other's keys.
    @Synchronized private fun key(create: Boolean): SecretKey {
        val store = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        val existing = store.getKey(ALIAS, null)
        if (existing != null) return existing as SecretKey
        check(create && !store.containsAlias(ALIAS))
        val spec = KeyGenParameterSpec.Builder(
            ALIAS, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT,
        ).setKeySize(256)
            .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
            .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
            .build()
        return KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore").run {
            init(spec)
            generateKey()
        }
    }

    fun seal(purpose: ByteArray, data: ByteArray): ByteArray {
        require(purpose.isNotEmpty())
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.ENCRYPT_MODE, key(create = true))
        val iv = cipher.iv
        check(iv.size == IV_BYTES)
        cipher.updateAAD(purpose)
        return iv + cipher.doFinal(data)
    }

    fun open(purpose: ByteArray, data: ByteArray): ByteArray {
        require(purpose.isNotEmpty() && data.size >= IV_BYTES + TAG_BITS / 8)
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.DECRYPT_MODE, key(create = false), GCMParameterSpec(TAG_BITS, data, 0, IV_BYTES))
        cipher.updateAAD(purpose)
        return cipher.doFinal(data, IV_BYTES, data.size - IV_BYTES)
    }
}
