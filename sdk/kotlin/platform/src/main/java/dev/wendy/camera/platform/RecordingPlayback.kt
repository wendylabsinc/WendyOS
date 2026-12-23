package dev.wendy.camera.platform

import java.io.File
import java.nio.file.Files
import java.util.Base64
import org.json.JSONArray
import org.json.JSONObject

/** [id] joins this track to its samples, video and audio within one episode. */
data class RecordingTrack(val id: String, val name: String, val kind: String, val detail: String = "")

/**
 * A timestamped reading. [value] is null without a scalar measurement. [image] contains
 * encoded image bytes when available. Absent images and point clouds use empty arrays.
 */
class RecordingSample(
    val track: String,
    val seconds: Double,
    val label: String = "",
    val detail: String = "",
    val unit: String = "",
    val value: Double? = null,
    val image: ByteArray = byteArrayOf(),
    /** Packed x, y, z triples. */
    val points: FloatArray = floatArrayOf(),
)

/** A cached video with one episode timestamp in [times] for each frame, in seconds. */
class RecordingVideo(val track: String, val path: String, val times: DoubleArray)

/** A cached audio segment. [start] and [end] are seconds on the episode clock. */
data class RecordingAudio(val track: String, val path: String, val start: Double, val end: Double)

/**
 * A downloaded episode. Subtract [start] from a timestamp to get a position in seconds
 * relative to the beginning. Check [warnings] for tracks that could only be partly read.
 * Delete the temporary files in [videos] and [audio] once all readers have finished.
 */
class RecordingPlayback(
    val start: Double,
    val end: Double,
    val tracks: List<RecordingTrack> = emptyList(),
    val samples: List<RecordingSample> = emptyList(),
    val videos: List<RecordingVideo> = emptyList(),
    val audio: List<RecordingAudio> = emptyList(),
    val warnings: List<String> = emptyList(),
)

// Native Go nil slices encode as null. Wrong container and row types are errors.
private fun JSONObject.array(key: String): JSONArray =
    if (isNull(key)) JSONArray() else optJSONArray(key) ?: invalid(key)

private inline fun <T> JSONObject.rows(key: String, decode: (JSONObject) -> T): List<T> {
    val rows = array(key)
    return List(rows.length()) { decode(rows.row(it)) }
}

private fun JSONObject.mediaPath(cache: File): String {
    val path = File(requiredString("Path"))
    // Only the host's own direct cache files may be played, shared, or retired.
    require(path.isAbsolute && path.parentFile?.canonicalFile == cache &&
        !Files.isSymbolicLink(path.toPath()) && path.isFile) { "Recording media is unavailable" }
    return path.absolutePath
}

private fun JSONObject.points(): FloatArray {
    val points = array("Points")
    require(points.length() <= 4096) { "Recording point sample exceeds the native limit" }
    fun JSONObject.coordinate(key: String) = decimal(key).toFloat().takeIf(Float::isFinite) ?: invalid(key)
    return FloatArray(points.length() * 3).also { packed ->
        for (i in 0 until points.length()) {
            val point = points.row(i)
            packed[i * 3] = point.coordinate("X")
            packed[i * 3 + 1] = point.coordinate("Y")
            packed[i * 3 + 2] = point.coordinate("Z")
        }
    }
}

private fun JSONObject.videoTimes(): DoubleArray {
    val times = array("Times")
    require(times.length() in 1..20_000) { "Invalid recording frame count" }
    var previous = Long.MIN_VALUE
    return DoubleArray(times.length()) { index ->
        val time = times.opt(index).integer("Times")
        require(time >= previous) { "Recording frame timestamps are out of order" }
        previous = time
        time / 1e9
    }
}

internal fun decodePlayback(value: Any?, cacheDir: File): RecordingPlayback {
    val row = value as? JSONObject ?: invalid("recording")
    val start = row.integer("Start")
    val end = row.integer("End")
    require(end > start) { "Invalid recording time range" }
    val cache = cacheDir.canonicalFile
    val tracks = row.rows("Tracks") {
        val id = it.requiredString("ID")
        RecordingTrack(id, it.optionalString("Name") ?: id, it.requiredString("Kind"), it.optionalString("Detail").orEmpty())
    }
    require(tracks.distinctBy { it.id }.size == tracks.size) { "Duplicate recording track" }
    val samples = row.rows("Samples") {
        RecordingSample(
            track = it.requiredString("Track"),
            seconds = it.integer("Time") / 1e9,
            label = it.optionalString("Label").orEmpty(),
            detail = it.optionalString("Detail").orEmpty(),
            unit = it.optionalString("Unit").orEmpty(),
            value = if (it.boolean("HasValue")) it.decimal("Value") else null,
            image = if (it.isNull("Image")) byteArrayOf() else Base64.getDecoder().decode(it.opt("Image") as? String ?: invalid("Image")),
            points = it.points(),
        )
    }.sortedBy { it.seconds }
    val videos = row.rows("Videos") {
        RecordingVideo(it.requiredString("Track"), it.mediaPath(cache), it.videoTimes())
    }
    val audio = row.rows("Audio") {
        val from = it.integer("Start")
        val to = it.integer("End")
        require(to > from) { "Invalid audio time range" }
        RecordingAudio(it.requiredString("Track"), it.mediaPath(cache), from / 1e9, to / 1e9)
    }.sortedBy { it.start }
    return RecordingPlayback(start / 1e9, end / 1e9, tracks, samples, videos, audio,
        if (row.isNull("Warnings")) emptyList() else row.strings("Warnings"))
}
