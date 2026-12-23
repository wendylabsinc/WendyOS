package dev.wendy.camera.platform

import org.json.JSONArray
import org.json.JSONObject

// JSONObject getters coerce values, including strings and fractional timestamps.
internal fun invalid(field: String): Nothing = throw IllegalArgumentException("Invalid host response field: $field")
internal fun JSONArray.row(index: Int) = opt(index) as? JSONObject ?: invalid("row $index")
internal fun JSONObject.boolean(key: String) = opt(key) as? Boolean ?: invalid(key)
internal fun JSONObject.optionalString(key: String): String? =
    if (has(key)) (opt(key) as? String ?: invalid(key)).takeIf(String::isNotBlank) else null
internal fun JSONObject.requiredString(key: String) = optionalString(key) ?: invalid(key)
internal fun Any?.integer(key: String): Long = when (this) {
    is Long -> this
    is Int -> toLong()
    else -> invalid(key)
}
internal fun JSONObject.integer(key: String) = opt(key).integer(key)
internal fun JSONObject.decimal(key: String) =
    (opt(key) as? Number)?.toDouble()?.takeIf(Double::isFinite) ?: invalid(key)
internal fun JSONObject.strings(key: String): List<String> {
    val array = opt(key) as? JSONArray ?: invalid(key)
    return List(array.length()) { array.opt(it) as? String ?: invalid(key) }
}
