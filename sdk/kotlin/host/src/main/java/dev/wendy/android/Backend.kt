package dev.wendy.android

import android.app.Application
import dev.wendy.camera.platform.HostMedia
import dev.wendy.camera.platform.PreviewTransport
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import org.json.JSONArray
import org.json.JSONObject

internal object NativeBridge {
    init { System.loadLibrary("wendy") }
    external fun invoke(request: ByteArray): ByteArray
    external fun attach(platform: PlatformServices)
}

class BackendFailure(message: String, val identityRecovery: Boolean = false) : Exception(message)

class Backend(private val app: Application) {
    val previews = PreviewTransport(::call)
    val media by lazy { HostMedia(previews, app.cacheDir) }

    suspend fun initialize() = call("Initialize", app.noBackupFilesDir.resolve("wendy").absolutePath, app.cacheDir.absolutePath)
    suspend fun call(method: String, vararg args: Any?): Any? = withContext(Dispatchers.IO) {
        val request = JSONObject().put("method", method).put("args", JSONArray(args.toList()))
        val result = JSONObject(NativeBridge.invoke(request.toString().toByteArray(Charsets.UTF_8)).toString(Charsets.UTF_8))
        val error = result.optString("error")
        if (error.isNotEmpty()) throw BackendFailure(error, result.optBoolean("identityRecovery"))
        result.opt("value").takeUnless { it == JSONObject.NULL }
    }
}

/** A process owns one native runtime. Override the notification hooks for a custom launcher. */
open class WendyApplication : Application() {
    open val notificationIcon: Int get() = android.R.drawable.stat_notify_sync
    open fun notificationIntent(): android.content.Intent {
        val launcher = requireNotNull(packageManager.getLaunchIntentForPackage(packageName)) {
            "Override notificationIntent() when the app has no launcher activity"
        }
        return android.content.Intent().setComponent(requireNotNull(launcher.component))
    }
    /** Prevent account switching while the optional tunnel owns the current identity. */
    @Volatile var vpnEngaged = false
    @Volatile var visible = false
    override fun onCreate() { super.onCreate(); NativeBridge.attach(PlatformServices(this)) }
    val backend by lazy { Backend(this) }
    private val runtimeScope = kotlinx.coroutines.CoroutineScope(kotlinx.coroutines.SupervisorJob() + Dispatchers.Main.immediate)
    val mobileRuntime by lazy { MobileRuntime(runtimeScope) { active, account, organization -> backend.call("SetMobileState", active, account, organization); Unit } }
}

fun Any?.obj(): JSONObject = this as? JSONObject ?: JSONObject()
fun Any?.items(): List<JSONObject> = (this as? JSONArray)?.let { array ->
    (0 until array.length()).mapNotNull { array.optJSONObject(it) }
} ?: emptyList()
fun JSONObject.text(vararg names: String): String = names.firstNotNullOfOrNull { name ->
    opt(name)?.takeUnless { it == JSONObject.NULL }?.toString()?.takeIf { it.isNotBlank() }
} ?: ""
fun JSONObject.number(vararg names: String): Long = names.firstOrNull { has(it) }?.let { optLong(it) } ?: 0L
fun JSONObject.child(vararg names: String): JSONObject = names.firstNotNullOfOrNull { optJSONObject(it) } ?: JSONObject()
fun JSONObject.list(vararg names: String): List<JSONObject> = names.firstNotNullOfOrNull { optJSONArray(it) }.items()
fun JSONObject.flag(vararg names: String): Boolean = names.firstOrNull { has(it) }?.let { optBoolean(it) } ?: false

fun json(vararg entries: Pair<String, Any?>): JSONObject = JSONObject().apply { entries.forEach { (k,v) -> put(k,v) } }

data class Device(val id: String, val name: String, val selector: String, val transport: String, val lite: Boolean = false, val requiresMTLS: Boolean = false) {
    /** The readable name shown in the interface; [name] and [selector] stay the address. */
    val title: String get() = DeviceDisplayName.title(name.ifBlank { selector })
    /**
     * This device in a newer discovery, for a retry. A later sighting may find a new address, but cannot
     * downgrade the mTLS requirement of a LAN or USB device (iOS retryConnection).
     */
    fun resighted(sightings: List<Device>): Device {
        val current = sightings.firstOrNull { it.id == id } ?: return this
        return if (requiresMTLS && current.transport in setOf("LAN", "USB")) current.copy(requiresMTLS = true) else current
    }
    // A Cloud page is bound to its selector. A LAN sighting of the same device would strand the page.
    suspend fun retryTarget(nearby: suspend () -> List<Device>): Device =
        if (selector.startsWith("cloud://")) this else resighted(nearby())

    companion object {
        fun parse(value: JSONObject) = Device(value.text("id", "ID"), value.text("name", "Name"), value.text("selector", "Selector"), value.text("transport", "Transport"), value.flag("lite", "Lite"), value.flag("requiresMTLS", "RequiresMTLS"))
    }
}
