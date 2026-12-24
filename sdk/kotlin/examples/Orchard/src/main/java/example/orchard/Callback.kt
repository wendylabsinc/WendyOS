package example.orchard

import java.net.URI
import java.net.URLDecoder

// An unrelated App Link must not consume a pending attempt. The Go OAuth
// client verifies the actual issuer, state, destination and single-use code.
private fun query(raw: String): Map<String, List<String>>? = runCatching {
    val uri = URI(raw)
    require(uri.scheme == "https" && uri.host != null && uri.userInfo == null && uri.rawFragment == null)
    uri.rawQuery.split('&').groupBy(
        { URLDecoder.decode(it.substringBefore('='), "UTF-8") },
        { URLDecoder.decode(it.substringAfter('=', ""), "UTF-8") },
    )
}.getOrNull()

private fun Map<String, List<String>>.singleValue(key: String) =
    this[key]?.singleOrNull()?.takeIf { it.isNotBlank() }

internal fun loginState(raw: String): String? = query(raw)?.singleValue("state")

internal fun validCallback(redirect: String, state: String?, raw: String?): Boolean {
    if (state.isNullOrBlank() || raw == null || raw.substringBefore('?') != redirect) return false
    val fields = query(raw) ?: return false
    if (fields.singleValue("state") != state) return false
    if ("error" in fields) return fields.singleValue("error") != null && "code" !in fields
    return fields.singleValue("code") != null && fields.singleValue("iss") != null
}
