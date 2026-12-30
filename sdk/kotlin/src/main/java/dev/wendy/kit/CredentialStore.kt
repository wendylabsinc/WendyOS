package dev.wendy.kit

import java.io.IOException

/**
 * App-provided storage for one [WendyClient] on one deployment. Most apps can use
 * [WendyClient.persistent] for Android Keystore protection instead.
 *
 * Give each user and deployment a separate protected slot. Keep a single account
 * open per slot and coordinate access from other processes. Records are opaque
 * secrets. Protect them at rest, exclude them from backups and never log them.
 * Return exactly the bytes written by the SDK, without decoding or editing them.
 *
 * Calls are synchronous and serialized per account on worker threads. They may
 * run during automatic renewal, including while the app is in the background.
 * Do not launch UI, wait for a user or call back into the account. If locked,
 * throw [IOException] and let the app request access in the foreground before
 * retrying. Returning null for a locked slot would request a new sign-in.
 *
 * An exception signals a storage failure. WendyClient operations report [Failure.STORAGE]
 * or, if sign-in succeeded but persistence failed, [Profile.profileWarning].
 * The SDK retains this store until the account closes and outstanding calls finish.
 * Avoid capturing an Activity or View. [WendyClient.close] preserves the saved login.
 */
interface CredentialStore {
    /**
     * Reads the most recently committed login.
     *
     * @return A fresh array of up to 1 MiB, or null only if no record exists.
     * The SDK takes ownership of the returned array. An empty array is invalid.
     * @throws IOException if the record cannot be read or the slot is locked.
     */
    @Throws(IOException::class)
    fun load(): ByteArray?

    /**
     * Atomically replaces this slot before returning. Renewal can rotate credentials,
     * so writing later can lose the only usable login.
     *
     * @param record Borrowed bytes, between 1 byte and 1 MiB. The SDK zeroes the
     * array after this call, including when it throws. Copy any bytes you retain.
     * @throws IOException if the replacement could not be committed.
     */
    @Throws(IOException::class)
    fun save(record: ByteArray)

    /**
     * Removes this slot during [WendyClient.signOut]. Succeed if it is already empty.
     * The account signs out locally even if deletion fails.
     *
     * @throws IOException if a saved login could not be removed.
     */
    @Throws(IOException::class)
    fun clear()
}

// JNI resolves these methods on this SDK-owned object only. An app's store
// implementation remains a regular Kotlin call target, even under R8.
internal class CredentialStoreCallbacks(private val store: CredentialStore) {
    fun load(): ByteArray? = store.load()?.also { require(it.size in 1..MAX_RECORD_BYTES) }

    fun save(record: ByteArray) {
        try {
            require(record.size in 1..MAX_RECORD_BYTES)
            store.save(record)
        } finally {
            record.fill(0)
        }
    }

    fun clear() = store.clear()

    private companion object {
        const val MAX_RECORD_BYTES = 1 shl 20
    }
}
