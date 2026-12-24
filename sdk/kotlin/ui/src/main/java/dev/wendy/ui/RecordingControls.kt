package dev.wendy.ui

import dev.wendy.kit.*
import dev.wendy.kit.DiscoveredDevice as Device

import androidx.compose.foundation.Canvas
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.*
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clipToBounds
import androidx.compose.ui.draw.rotate
import androidx.compose.ui.geometry.CornerRadius
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.drawscope.DrawScope
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.unit.dp

private val recordingInk = Color(0xFF171C23)
private val recordingMint = Color(0xFF9FE2BF)

/** The kind menu shared by Data and the episode picker (iOS RecordingKindFilter). */
@Composable
fun RecordingKindFilter(selection: String?, select: (String?) -> Unit) {
    var open by remember { mutableStateOf(false) }
    Box {
        TextButton(onClick = { open = true }) {
            Text(selection?.let { if (it == "unknown") "Unknown" else recordingKindTitle(it) } ?: "All kinds", color = LensStyle.accent)
            Icon(Icons.Outlined.UnfoldMore, null, Modifier.size(16.dp), tint = LensStyle.accent)
        }
        DropdownMenu(open, onDismissRequest = { open = false }) {
            (listOf<String?>(null) + recordingKinds).forEach { kind ->
                DropdownMenuItem(text = { Text(kind?.let { if (it == "unknown") "Unknown" else recordingKindTitle(it) } ?: "All kinds") }, onClick = { open = false; select(kind) },
                    trailingIcon = { if (kind == selection) Icon(Icons.Outlined.Check, "Selected") })
            }
        }
    }
}

/** A real thumbnail when the device has a small preview, otherwise artwork for the recording's kind (iOS RecordingThumbnail). */
@Composable
fun RecordingThumbnail(device: Device, episode: RecordingEpisode, modifier: Modifier = Modifier) {
    val posters = LocalRecordingPosters.current
    val poster = posters?.poster(device, episode.id)
    val file = episode.previewFile
    if (posters != null && file != null && poster == null) LaunchedEffect(device.selector, episode.id, file) { posters.load(device, episode.id, file) }
    Box(modifier.clipToBounds(), contentAlignment = Alignment.Center) {
        if (poster is RecordingPoster.Still) { Image(poster.image, null, Modifier.fillMaxSize(), contentScale = ContentScale.Crop); return@Box }
        when (episode.kind) {
            "video" -> Canvas(Modifier.fillMaxSize().background(Color(0xFF242B35))) {
                var x = -size.height
                while (x < size.width) { drawLine(Color.White.copy(alpha = .035f), Offset(x, size.height), Offset(x + size.height, 0f), 8.dp.toPx()); x += 20.dp.toPx() }
            }
            "audio" -> Box(Modifier.fillMaxSize().background(Color(0xFFE8F6EE)), contentAlignment = Alignment.Center) {
                if (poster is RecordingPoster.Waveform) Canvas(Modifier.fillMaxSize()) { waveform(poster.peaks) }
                else Icon(Icons.Outlined.VolumeUp, null, Modifier.size(22.dp), tint = LensStyle.green)
            }
            "rosbag" -> Canvas(Modifier.fillMaxSize().background(recordingInk)) { topicBars(episode.previewCounts) }
            "images" -> Box(Modifier.fillMaxSize().background(Color(0xFFE6E2D8)), contentAlignment = Alignment.Center) {
                Box(Modifier.fillMaxWidth(.46f).fillMaxHeight(.52f)) {
                    Photo(Color(0xFFC9C4B8), Modifier.rotate(6f).offset(4.dp, (-3).dp))
                    Photo(Color(0xFFB8B2A5), Modifier.rotate(-4f).offset((-3).dp, 0.dp))
                    Photo(Color(0xFF9A978F), Modifier.offset(0.dp, 3.dp))
                }
            }
            "mixed" -> Box(Modifier.fillMaxSize().background(recordingInk), contentAlignment = Alignment.Center) { Icon(Icons.Outlined.Layers, null, Modifier.size(22.dp), tint = Color.White) }
            "dataset" -> Canvas(Modifier.fillMaxSize().background(Color(0xFFF9F9F9))) { datasetGrid(episode.previewCounts) }
            else -> Box(Modifier.fillMaxSize().background(MaterialTheme.colorScheme.onSurface.copy(alpha = .12f)), contentAlignment = Alignment.Center) {
                Icon(Icons.Outlined.Storage, null, Modifier.size(22.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
            }
        }
    }
}

@Composable
private fun Photo(color: Color, modifier: Modifier) {
    Box(modifier.fillMaxSize().background(color, RoundedCornerShape(5.dp)).border(2.dp, Color.White, RoundedCornerShape(5.dp)))
}

private fun DrawScope.waveform(peaks: List<Int>) {
    val step = (size.width - 12.dp.toPx()) / maxOf(1, peaks.size)
    peaks.forEachIndexed { i, peak ->
        val h = maxOf(2.dp.toPx(), peak / 255f * (size.height - 10.dp.toPx()))
        drawRoundRect(LensStyle.green, Offset(6.dp.toPx() + i * step, (size.height - h) / 2), Size(maxOf(1f, step - 1.dp.toPx()), h), CornerRadius(2.dp.toPx()))
    }
}

/** One meter per recorded topic; width is its message count relative to the busiest topic. */
private fun DrawScope.topicBars(counts: List<Long>) {
    val shown = counts.take(3)
    val peak = maxOf(1L, shown.maxOrNull() ?: 1L).toDouble()
    val colors = listOf(LensStyle.green, recordingMint, Color(0xFFFF9500))
    val inset = 6.dp.toPx(); val bar = 6.dp.toPx()
    shown.forEachIndexed { i, count ->
        val y = if (shown.size == 1) (size.height - bar) / 2 else 8.dp.toPx() + i * (size.height - 22.dp.toPx()) / maxOf(1, shown.size - 1)
        val width = size.width - 2 * inset
        drawRoundRect(Color.White.copy(alpha = .10f), Offset(inset, y), Size(width, bar), CornerRadius(2.dp.toPx()))
        drawRoundRect(colors[i], Offset(inset, y), Size(maxOf(3.dp.toPx(), (width * count / peak).toFloat()), bar), CornerRadius(2.dp.toPx()))
    }
}

private fun DrawScope.datasetGrid(counts: List<Long>) {
    val shown = counts.take(12)
    val peak = shown.maxOrNull() ?: 0L
    val gap = 3.dp.toPx(); val inset = 8.dp.toPx()
    val w = (size.width - 2 * inset - 5 * gap) / 6; val h = (size.height - 2 * inset - gap) / 2
    for (i in 0 until 12) {
        val count = shown.getOrElse(i) { 0L }
        val color = if (count == 0L) Color(0xFFE6E2D8) else if (count == peak) LensStyle.green else recordingMint
        drawRoundRect(color, Offset(inset + (i % 6) * (w + gap), inset + (i / 6) * (h + gap)), Size(w, h), CornerRadius(3.dp.toPx()))
    }
}

fun minuteSecond(seconds: Double): String { val total = seconds.toLong(); return "%d:%02d".format(total / 60, total % 60) }
