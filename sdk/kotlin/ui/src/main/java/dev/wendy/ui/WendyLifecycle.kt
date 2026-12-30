package dev.wendy.ui

import dev.wendy.kit.*

import android.app.Activity
import android.content.Intent
import android.net.Uri
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.lifecycle.compose.LifecycleStartEffect
import androidx.lifecycle.viewmodel.compose.viewModel

/**
 * Bind one activity's Wendy session to its started lifecycle. Call once at the root,
 * outside individual destinations. A short [backgroundGraceMillis] keeps previews
 * alive across brief trips to another activity. Use zero to suspend immediately.
 *
 * Install [WendyApplication] in the manifest. The default [model] is retained
 * across configuration changes. Hosts can supply their own [WendyModel] subclass.
 */
@Composable
fun WendySession(
    model: WendyModel = viewModel(),
    backgroundGraceMillis: Long = 0,
    content: @Composable (WendyModel) -> Unit,
) {
    require(backgroundGraceMillis >= 0)
    LifecycleStartEffect(model, backgroundGraceMillis) {
        model.setForeground(true)
        onStopOrDispose { model.setForeground(false, graceMillis = backgroundGraceMillis) }
    }
    CompositionLocalProvider(LocalWendyModel provides model) { content(model) }
}

/**
 * Open browser sign-in and external web links. Loopback links instead update
 * [WendyModel.appURL] so the activity can present an [AppBrowser] for the device.
 */
fun WendyModel.openLink(activity: Activity, url: String) {
    try {
        val uri = Uri.parse(url)
        require(uri.scheme in setOf("https", "http") && !uri.host.isNullOrBlank()) { "Unsupported link" }
        if (uri.host in setOf("127.0.0.1", "localhost")) appURL = url
        else activity.startActivity(Intent(Intent.ACTION_VIEW, uri))
    } catch (e: Exception) {
        error = e.message ?: "Could not open the link."
    }
}
