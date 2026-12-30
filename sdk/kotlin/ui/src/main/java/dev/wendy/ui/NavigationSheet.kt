package dev.wendy.ui

import dev.wendy.kit.*

import androidx.compose.foundation.layout.*
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.outlined.ArrowBack
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp

/**
 * A tall bottom sheet with its own page stack, as iOS presents a NavigationStack in a sheet.
 * [title] names the first page; pushed pages show a back arrow.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun NavigationSheet(title: String, dismiss: () -> Unit, actions: @Composable RowScope.() -> Unit = {}, content: @Composable () -> Unit) {
    val nav = remember { Navigator() }
    ModalBottomSheet(onDismissRequest = dismiss, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true), containerColor = MaterialTheme.colorScheme.background) {
        CompositionLocalProvider(LocalNavigator provides nav) {
            Column(Modifier.fillMaxWidth().fillMaxHeight(0.94f)) {
                Row(Modifier.fillMaxWidth().padding(horizontal = 12.dp).heightIn(min = 48.dp), verticalAlignment = Alignment.CenterVertically) {
                    val top = nav.top
                    if (top != null) IconButton(onClick = nav::pop) { Icon(Icons.AutoMirrored.Outlined.ArrowBack, "Back") }
                    Text(top?.title ?: title, Modifier.weight(1f).padding(horizontal = 8.dp), style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    if (top == null) actions() else top.actions?.invoke(this)
                    TextButton(onClick = dismiss) { Text("Done") }
                }
                androidx.activity.compose.BackHandler(nav.top != null) { nav.pop() }
                Box(Modifier.weight(1f)) { NavigationHost(nav, content) }
            }
        }
    }
}
