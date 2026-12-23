package dev.wendy.camera

import android.content.Context
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.AtomicFile
import android.util.Base64
import java.io.File
import java.security.KeyStore
import java.security.MessageDigest
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

/** Called synchronously by the Go credential store on worker threads. */
internal class AndroidCredentialStore(context: Context, settings: AccountSettings, slot: String) : CredentialStore {
    init { require(slot.isNotBlank()) { "An account slot is required" } }

    private val id = MessageDigest.getInstance("SHA-256")
        .digest((settings.encode().toString() + "\u0000" + slot).toByteArray())
    private val alias = "dev.wendy.camera." + Base64.encodeToString(id, Base64.NO_WRAP or Base64.URL_SAFE)
    private val file by lazy { AtomicFile(File(context.noBackupFilesDir, alias)) }

    private fun keys() = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }

    private fun createKey(): SecretKey {
        val params = KeyGenParameterSpec.Builder(
            alias, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT,
        ).setBlockModes(KeyProperties.BLOCK_MODE_GCM)
            .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
            .setKeySize(256)
            .build()
        return KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore").run {
            init(params)
            generateKey()
        }
    }

    @Synchronized override fun load(): ByteArray? {
        // AtomicFile can restore a backup left by an interrupted update even
        // when the base path is absent. Let it recover before testing absence.
        val bytes = file.readRecord() ?: return null
        require(bytes.size > 12 + 16)
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        val key = checkNotNull(keys().getKey(alias, null) as? SecretKey)
        cipher.init(Cipher.DECRYPT_MODE, key, GCMParameterSpec(128, bytes, 0, 12))
        cipher.updateAAD(id)
        return cipher.doFinal(bytes, 12, bytes.size - 12)
    }

    @Synchronized override fun save(record: ByteArray) {
        try {
            val key = keys().getKey(alias, null) as? SecretKey ?: createKey()
            val cipher = Cipher.getInstance("AES/GCM/NoPadding")
            cipher.init(Cipher.ENCRYPT_MODE, key)
            check(cipher.iv.size == 12)
            cipher.updateAAD(id)
            val protected = cipher.iv + cipher.doFinal(record)
            file.commit(protected)
        } finally {
            record.fill(0)
        }
    }

    @Synchronized override fun clear() {
        file.delete()
        keys().run { if (containsAlias(alias)) deleteEntry(alias) }
        check(!file.baseFile.exists())
    }
}
