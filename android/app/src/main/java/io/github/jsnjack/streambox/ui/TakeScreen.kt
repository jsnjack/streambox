package io.github.jsnjack.streambox.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Checkbox
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.core.LibraryVideo
import io.github.jsnjack.streambox.core.Playability
import io.github.jsnjack.streambox.platform.Mode
import io.github.jsnjack.streambox.platform.formatSize

/**
 * Take with you: tick videos to keep on this device. They download at once
 * (over the home Wi-Fi at full speed, or the VPN), and play on the TV here
 * even while the VPN is down.
 */
@Composable
fun TakeScreen(model: AppViewModel, modifier: Modifier = Modifier) {
    val library by model.library.collectAsStateWithLifecycle()
    val settings by model.settings.collectAsStateWithLifecycle()
    val sharing by model.sharing.collectAsStateWithLifecycle()
    val status by model.status.collectAsStateWithLifecycle()
    val choice by model.tvChoice.collectAsStateWithLifecycle()
    LaunchedEffect(Unit) { model.loadLibrary() }
    val videos = library.list?.videos.orEmpty()
    val folders = remember(videos) { videos.groupBy { it.folder } }
    val canPlay = sharing.mode == Mode.SHARE

    LazyColumn(modifier.fillMaxSize(), contentPadding = PaddingValues(16.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
        item {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp), modifier = Modifier.padding(bottom = 8.dp)) {
                Text(stringResource(R.string.take_intro), style = MaterialTheme.typography.bodyMedium)
                Text(
                    stringResource(R.string.take_kept, settings.pinned.size, formatSize(status?.cached ?: 0)),
                    style = MaterialTheme.typography.labelLarge,
                )
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    OutlinedButton(onClick = model::loadLibrary, enabled = !library.loading) { Text(stringResource(R.string.take_refresh)) }
                    if (settings.pinned.isNotEmpty() && sharing.mode == null) {
                        OutlinedButton(onClick = model::downloadNow) { Text(stringResource(R.string.take_download_now)) }
                    }
                }
                if (library.stale && !library.loading) {
                    val note = if (library.list != null) R.string.take_offline else R.string.take_unreachable
                    Text(stringResource(note), style = MaterialTheme.typography.bodySmall, color = CheckColors.warn)
                }
                if (library.loading && library.list == null) {
                    Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp)
                        Text(stringResource(R.string.take_loading))
                    }
                }
                if (!library.loading && library.list != null && videos.isEmpty()) Text(stringResource(R.string.take_empty))
            }
        }
        for ((folder, inFolder) in folders) {
            if (folder.isNotEmpty()) {
                item(key = "folder:$folder") {
                    Text(folder, style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(top = 12.dp, bottom = 4.dp))
                }
            }
            items(inFolder, key = { it.id }) { video ->
                val ready = status?.readyIds?.contains(video.id) == true
                val progress = status?.progress?.get(video.id)
                VideoRow(
                    video = video,
                    kept = video.id in settings.pinned,
                    ready = ready,
                    progress = progress,
                    // Only while sharing: that is when the relay knows the link's speed.
                    playability = if (canPlay) Playability.of(ready, video.duration, video.size, progress ?: 0f, status?.speed ?: 0.0) else null,
                    canPlay = canPlay,
                    onKeep = { model.setPinned(video.id, it) },
                    onPlay = { model.chooseTv(video) },
                )
                HorizontalDivider()
            }
        }
    }
    choice?.let { TvDialog(model, it) }
}

@Composable
private fun VideoRow(
    video: LibraryVideo,
    kept: Boolean,
    ready: Boolean,
    progress: Float?,
    playability: Playability?,
    canPlay: Boolean,
    onKeep: (Boolean) -> Unit,
    onPlay: () -> Unit,
) {
    Row(verticalAlignment = Alignment.CenterVertically, modifier = Modifier.fillMaxWidth()) {
        Checkbox(checked = kept, onCheckedChange = onKeep)
        Column(Modifier.weight(1f).padding(vertical = 6.dp)) {
            Text(video.title, maxLines = 2, overflow = TextOverflow.Ellipsis)
            val details = buildList {
                if (video.episode.isNotEmpty()) add(video.episode)
                if (video.size > 0) add(formatSize(video.size))
                if (video.watched) add(stringResource(R.string.take_watched))
                when {
                    ready -> add(stringResource(R.string.take_ready))
                    playability == Playability.Now -> add(stringResource(R.string.take_plays_now))
                    playability is Playability.StartsIn -> add(stringResource(R.string.take_starts_in, playability.minutes))
                }
            }
            Text(details.joinToString(" · "), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            if (kept && !ready && progress != null) {
                LinearProgressIndicator(progress = { progress }, modifier = Modifier.fillMaxWidth().padding(top = 4.dp))
            }
        }
        if (canPlay) {
            IconButton(onClick = onPlay) {
                Icon(painterResource(R.drawable.ic_play), contentDescription = stringResource(R.string.take_play_on_tv))
            }
        }
    }
}

@Composable
private fun TvDialog(model: AppViewModel, choice: TvChoice) {
    AlertDialog(
        onDismissRequest = model::closeTvChoice,
        title = { Text(stringResource(R.string.tv_choose_title, choice.video.title), maxLines = 2, overflow = TextOverflow.Ellipsis) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                when {
                    choice.searching -> Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp)
                        Text(stringResource(R.string.tv_searching))
                    }
                    choice.devices.isEmpty() -> Text(stringResource(R.string.tv_none))
                    else -> for (device in choice.devices) {
                        TextButton(onClick = { model.playOn(device) }, modifier = Modifier.fillMaxWidth()) {
                            Text(if (device.model.isNotEmpty()) "${device.name} · ${device.model}" else device.name, modifier = Modifier.fillMaxWidth())
                        }
                    }
                }
                choice.failure?.let { failure ->
                    Text(failure.error, color = MaterialTheme.colorScheme.error)
                    failure.hint?.let { Text(it, style = MaterialTheme.typography.bodySmall) }
                }
            }
        },
        confirmButton = {
            TextButton(onClick = { model.chooseTv(choice.video) }, enabled = !choice.searching) { Text(stringResource(R.string.tv_search_again)) }
        },
        dismissButton = { TextButton(onClick = model::closeTvChoice) { Text(stringResource(R.string.cancel)) } },
    )
}
