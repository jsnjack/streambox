package io.github.jsnjack.streambox.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.shape.CornerSize
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Checkbox
import androidx.compose.material3.CheckboxDefaults
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.core.Device
import io.github.jsnjack.streambox.core.LibraryVideo
import io.github.jsnjack.streambox.core.Playability
import io.github.jsnjack.streambox.core.RelayStatus
import io.github.jsnjack.streambox.platform.Mode
import io.github.jsnjack.streambox.platform.formatSize

/** What the Take with you page shows. */
data class TakeUi(
    val library: LibraryUi,
    /** The videos to keep on this device. */
    val pinned: Set<String> = emptySet(),
    val mode: Mode? = null,
    val status: RelayStatus? = null,
    val choice: TvChoice? = null,
)

/** What the Take with you page's controls do. */
interface TakeActions {
    fun refresh()
    fun downloadNow()
    fun keep(video: LibraryVideo, keep: Boolean)
    fun chooseTv(video: LibraryVideo)
    fun playOn(device: Device)
    fun closeTvChoice()
}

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
    val actions = remember(model) {
        object : TakeActions {
            override fun refresh() = model.loadLibrary()
            override fun downloadNow() = model.downloadNow()
            override fun keep(video: LibraryVideo, keep: Boolean) = model.setPinned(video.id, keep)
            override fun chooseTv(video: LibraryVideo) = model.chooseTv(video)
            override fun playOn(device: Device) = model.playOn(device)
            override fun closeTvChoice() = model.closeTvChoice()
        }
    }
    TakePage(TakeUi(library, settings.pinned, sharing.mode, status, choice), actions, modifier)
}

/** The Take with you page itself: the videos on one card per folder. */
@Composable
fun TakePage(state: TakeUi, actions: TakeActions, modifier: Modifier = Modifier) {
    val videos = state.library.list?.videos.orEmpty()
    val folders = remember(videos) { videos.groupBy { it.folder } }
    LazyColumn(
        modifier.fillMaxSize(),
        contentPadding = PaddingValues(start = 24.dp, end = 24.dp, top = TITLE_AIR, bottom = 32.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        item { Header(state, actions, Modifier.widthIn(max = COLUMN_MAX_WIDTH).fillMaxWidth()) }
        for ((folder, inFolder) in folders) {
            item(key = "folder:$folder") {
                GroupName(folder.ifEmpty { stringResource(R.string.take_no_folder) }, Modifier.widthIn(max = COLUMN_MAX_WIDTH).fillMaxWidth())
            }
            itemsIndexed(inFolder, key = { _, video -> video.id }) { i, video ->
                val square = CornerSize(0.dp)
                val shape = CardShape.copy(
                    topStart = if (i == 0) CardShape.topStart else square, topEnd = if (i == 0) CardShape.topEnd else square,
                    bottomStart = if (i == inFolder.lastIndex) CardShape.bottomStart else square,
                    bottomEnd = if (i == inFolder.lastIndex) CardShape.bottomEnd else square,
                )
                Column(Modifier.widthIn(max = COLUMN_MAX_WIDTH).fillMaxWidth().clip(shape).background(AppTheme.colors.card)) {
                    if (i > 0) RowLine()
                    VideoRow(video, state, actions)
                }
            }
        }
    }
    state.choice?.let { TvDialog(it, actions) }
}

@Composable
private fun Header(state: TakeUi, actions: TakeActions, modifier: Modifier) {
    val library = state.library
    Column(modifier) {
        val kept = stringResource(R.string.take_kept, state.pinned.size)
        val stored = state.status?.cached?.takeIf { it > 0 }?.let { stringResource(R.string.take_stored, formatSize(it)) }
        PageTitle(stringResource(R.string.take_title), listOfNotNull(kept, stored).joinToString(" · "), Modifier.padding(start = 16.dp))
        Gap(16.dp)
        Text(
            stringResource(R.string.take_intro), style = MaterialTheme.typography.bodyMedium, color = AppTheme.colors.muted,
            modifier = Modifier.padding(horizontal = 16.dp),
        )
        Gap(16.dp)
        Row(horizontalArrangement = Arrangement.spacedBy(12.dp), verticalAlignment = Alignment.CenterVertically) {
            if (state.pinned.isNotEmpty() && state.mode == null) {
                PrimaryButton(onClick = actions::downloadNow) { Text(stringResource(R.string.take_download_now)) }
            }
            QuietButton(onClick = actions::refresh, enabled = !library.loading) { Text(stringResource(R.string.take_refresh)) }
            if (library.loading) Busy()
        }
        if (library.stale && !library.loading) {
            Gap()
            NoteBanner(stringResource(if (library.list != null) R.string.take_offline else R.string.take_unreachable))
        }
        val note = when {
            library.list?.videos?.isEmpty() == true -> R.string.take_empty
            library.loading && library.list == null -> R.string.take_loading
            else -> null
        }
        note?.let {
            Gap()
            Text(stringResource(it), style = MaterialTheme.typography.bodyMedium, modifier = Modifier.padding(horizontal = 16.dp))
        }
    }
}

@Composable
private fun VideoRow(video: LibraryVideo, state: TakeUi, actions: TakeActions) {
    val c = AppTheme.colors
    val status = state.status
    val kept = video.id in state.pinned
    val ready = status?.readyIds?.contains(video.id) == true
    val progress = status?.progress?.get(video.id)
    // Only while sharing: that is when the relay knows the link's speed.
    val canPlay = state.mode == Mode.SHARE
    val playability = if (canPlay) Playability.of(ready, video.duration, video.size, progress ?: 0f, status?.speed ?: 0.0) else null
    Row(
        Modifier.fillMaxWidth().toggleable(value = kept, role = Role.Checkbox) { actions.keep(video, it) }
            .heightIn(min = ROW_HEIGHT).padding(start = 16.dp, end = 8.dp, top = 10.dp, bottom = 10.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Checkbox(
            checked = kept, onCheckedChange = null,
            colors = CheckboxDefaults.colors(checkedColor = c.blueInk, uncheckedColor = c.idle, checkmarkColor = Color.White),
        )
        Spacer(Modifier.width(14.dp))
        Column(Modifier.weight(1f)) {
            Text(video.title, style = MaterialTheme.typography.titleSmall, maxLines = 2, overflow = TextOverflow.Ellipsis)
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
            Text(details.joinToString(" · "), style = MaterialTheme.typography.bodySmall, color = c.muted)
            if (kept && !ready && progress != null) {
                LinearProgressIndicator(
                    progress = { progress }, color = c.blue, trackColor = c.line, drawStopIndicator = {},
                    modifier = Modifier.fillMaxWidth().padding(top = 6.dp, end = 8.dp),
                )
            }
        }
        if (canPlay) {
            IconButton(onClick = { actions.chooseTv(video) }) {
                Icon(painterResource(R.drawable.ic_play), contentDescription = stringResource(R.string.take_play_on_tv), tint = c.link)
            }
        }
    }
}

@Composable
private fun TvDialog(choice: TvChoice, actions: TakeActions) {
    val c = AppTheme.colors
    AlertDialog(
        onDismissRequest = actions::closeTvChoice,
        title = { Text(stringResource(R.string.tv_choose_title, choice.video.title), maxLines = 2, overflow = TextOverflow.Ellipsis) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                when {
                    choice.searching -> Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                        Busy()
                        Text(stringResource(R.string.tv_searching))
                    }
                    choice.devices.isEmpty() -> Text(stringResource(R.string.tv_none))
                    else -> for (device in choice.devices) {
                        Column(Modifier.clip(CardShape).background(c.page).clickable(role = Role.Button) { actions.playOn(device) }) {
                            CardRow(
                                device.name, device.model.ifEmpty { null },
                                leading = { Icon(painterResource(R.drawable.ic_cast), contentDescription = null, tint = c.link, modifier = Modifier.size(24.dp)) },
                            )
                        }
                    }
                }
                choice.failure?.let { ErrorBanner(it.error, it.hint) }
            }
        },
        confirmButton = {
            LinkButton(onClick = { actions.chooseTv(choice.video) }, enabled = !choice.searching) { Text(stringResource(R.string.tv_search_again)) }
        },
        dismissButton = { LinkButton(onClick = actions::closeTvChoice) { Text(stringResource(R.string.cancel)) } },
    )
}
