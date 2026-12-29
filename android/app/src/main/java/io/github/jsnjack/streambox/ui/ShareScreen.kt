package io.github.jsnjack.streambox.ui

import android.annotation.SuppressLint
import android.content.Context
import android.content.Intent
import android.provider.Settings
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.layout.wrapContentWidth
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Slider
import androidx.compose.material3.SliderDefaults
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import androidx.core.net.toUri
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.core.RelayStatus
import io.github.jsnjack.streambox.platform.AppSettings
import io.github.jsnjack.streambox.platform.AutoShareNetwork
import io.github.jsnjack.streambox.platform.Mode
import io.github.jsnjack.streambox.platform.Networks
import io.github.jsnjack.streambox.platform.Sharing
import io.github.jsnjack.streambox.platform.formatSize
import io.github.jsnjack.streambox.platform.formatSpeed
import io.github.jsnjack.streambox.platform.ignoresBatteryOptimizations

/** What the Share page shows. */
data class ShareUi(
    val settings: AppSettings,
    val server: ServerCheck,
    /** What the relay service does; null while stopped. */
    val mode: Mode? = null,
    /** Why sharing stopped when nobody asked it to. */
    val stopped: String? = null,
    val status: RelayStatus? = null,
    /** This Wi-Fi; null without one. */
    val wifi: AutoShareNetwork? = null,
    val vpn: Boolean = false,
    /** Whether the server's address is on this Wi-Fi. */
    val home: Boolean = false,
    /** Whether Android lets the app start sharing in the background. */
    val runsInBackground: Boolean = true,
) {
    val serverAnswers: Boolean get() = server.state == ServerCheck.State.OK || status?.serverReachable == true

    /** At home the TVs see the server itself, so there is nothing to share. */
    val atHome: Boolean get() = home && server.state == ServerCheck.State.OK
}

/** What the Share page's controls do. */
interface ShareActions {
    fun share()
    fun stop()
    fun setAutoShare(on: Boolean)
    fun forgetAutoShare(network: AutoShareNetwork)
    fun allowBackground()
    fun setRelayName(name: String)
    fun setCacheGigabytes(gigabytes: Int)
    fun pairAgain()
    fun unpair()
}

/** The share switch, the connection, what the TVs do, auto-share and this device's settings. */
@Composable
fun ShareScreen(model: AppViewModel, onShare: () -> Unit, modifier: Modifier = Modifier) {
    val context = LocalContext.current
    val settings by model.settings.collectAsStateWithLifecycle()
    val sharing by model.sharing.collectAsStateWithLifecycle()
    val status by model.status.collectAsStateWithLifecycle()
    val network by model.network.collectAsStateWithLifecycle()
    val server by model.server.collectAsStateWithLifecycle()
    val local = network.local
    val state = ShareUi(
        settings = settings, server = server, mode = sharing.mode, stopped = sharing.stopped, status = status,
        wifi = local?.identity, vpn = network.vpn, home = local != null && Networks.clash(local, server.address),
        runsInBackground = ignoresBatteryOptimizations(context),
    )
    val actions = object : ShareActions {
        override fun share() = onShare()
        override fun stop() = Sharing.stop(context)
        override fun setAutoShare(on: Boolean) = model.setAutoShare(on)
        override fun forgetAutoShare(network: AutoShareNetwork) = model.forgetAutoShare(network)
        override fun allowBackground() = askToRunInBackground(context)
        override fun setRelayName(name: String) = model.setRelayName(name)
        override fun setCacheGigabytes(gigabytes: Int) = model.setCacheGigabytes(gigabytes)
        override fun pairAgain() = model.openPairing()
        override fun unpair() = model.unpair()
    }
    SharePage(state, actions, modifier)
}

/** The Share page itself: one column, or two where there is room, as on a tablet in landscape. */
@Composable
fun SharePage(state: ShareUi, actions: ShareActions, modifier: Modifier = Modifier) {
    BoxWithConstraints(modifier.fillMaxSize()) {
        val wide = maxWidth >= 900.dp
        Column(Modifier.fillMaxSize().verticalScroll(rememberScrollState()).padding(horizontal = 24.dp).padding(top = TITLE_AIR, bottom = 32.dp)) {
            if (wide) {
                PageTitle(stringResource(R.string.app_name), stateLine(state), Modifier.padding(start = 16.dp))
                Gap(24.dp)
                Row(horizontalArrangement = Arrangement.spacedBy(24.dp)) {
                    Column(Modifier.weight(1f)) { SharingCards(state, actions) }
                    Column(Modifier.weight(1f)) { DeviceCards(state, actions) }
                }
            } else {
                Column(Modifier.fillMaxWidth().wrapContentWidth(Alignment.CenterHorizontally).widthIn(max = COLUMN_MAX_WIDTH)) {
                    PageTitle(stringResource(R.string.app_name), stateLine(state), Modifier.padding(start = 16.dp))
                    Gap(24.dp)
                    SharingCards(state, actions)
                    Gap(20.dp)
                    DeviceCards(state, actions)
                }
            }
        }
    }
}

/** The state under the big title, such as "Sharing with the TVs here · 1 TV watching". */
@Composable
private fun stateLine(state: ShareUi): String = when (state.mode) {
    Mode.SHARE -> {
        val watching = state.status?.watching ?: 0
        val sharing = stringResource(R.string.state_sharing)
        if (watching > 0) "$sharing · ${pluralStringResource(R.plurals.tvs_watching, watching, watching)}" else sharing
    }
    Mode.DOWNLOAD -> stringResource(R.string.share_switch_download)
    null -> stringResource(if (state.atHome) R.string.state_home else R.string.state_idle)
}

@Composable
private fun SharingCards(state: ShareUi, actions: ShareActions) {
    val status = state.status
    val sharing = state.mode == Mode.SHARE
    state.stopped?.let {
        ErrorBanner(it)
        Gap()
    }
    if (sharing) {
        status?.announceError?.let {
            ErrorBanner(it)
            Gap()
        }
    }
    Hint(state, actions)
    CardGroup(
        listOf(
            {
                SwitchRow(
                    stringResource(if (state.mode == Mode.DOWNLOAD) R.string.share_switch_download else R.string.share_switch),
                    when {
                        sharing && !status?.announcedName.isNullOrEmpty() -> stringResource(R.string.share_tvs_see, status.announcedName)
                        state.atHome -> stringResource(R.string.share_not_needed)
                        else -> stringResource(R.string.share_note)
                    },
                    checked = state.mode != null,
                    onChange = { on -> if (on) actions.share() else actions.stop() },
                    enabled = state.mode != null || (state.wifi != null && !state.atHome),
                )
            },
            {
                SwitchRow(
                    stringResource(R.string.auto_share), stringResource(R.string.auto_share_note),
                    checked = state.wifi != null && state.wifi in state.settings.autoShare, onChange = actions::setAutoShare, enabled = state.wifi != null,
                )
            },
        ),
    )
    if (state.settings.autoShare.isNotEmpty() && !state.runsInBackground) {
        Gap()
        NoteBanner(stringResource(R.string.auto_share_battery)) {
            QuietButton(onClick = actions::allowBackground) { Text(stringResource(R.string.auto_share_battery_button)) }
        }
    }

    if (sharing && status != null) {
        GroupName(stringResource(R.string.group_tvs))
        val tvs = status.tvs.map<_, @Composable () -> Unit> { tv ->
            {
                CardRow(tv.name, tv.playing ?: tv.address, leading = { Dot(if (tv.playing != null) AppTheme.colors.good else AppTheme.colors.idle) })
            }
        }
        val none: @Composable () -> Unit = {
            CardRow(stringResource(R.string.share_no_tvs), stringResource(R.string.share_no_tvs_advice), leading = { Dot(AppTheme.colors.idle) })
        }
        val browser: (@Composable () -> Unit)? = if (status.address.isEmpty()) {
            null
        } else {
            { SelectionContainer { CardRow(stringResource(R.string.share_browser), "http://${status.address}/ui") } }
        }
        CardGroup(tvs.ifEmpty { listOf(none) } + browser)
    }

    GroupName(stringResource(R.string.checks_title))
    ConnectionCard(state)
}

/** What to do next, when the connection needs something. */
@Composable
private fun Hint(state: ShareUi, actions: ShareActions) {
    val down = state.server.state == ServerCheck.State.DOWN && !state.serverAnswers
    when {
        state.server.state == ServerCheck.State.NOT_PAIRED -> {
            ErrorBanner(stringResource(R.string.check_server_unpaired), stringResource(R.string.hint_repair))
            Gap(8.dp)
            PrimaryButton(onClick = actions::pairAgain) { Text(stringResource(R.string.pair_again)) }
        }
        state.wifi == null -> NoteBanner(stringResource(R.string.hint_wifi))
        state.home && down -> ErrorBanner(stringResource(R.string.hint_clash_title), stringResource(R.string.hint_clash))
        state.atHome -> NoteBanner(stringResource(R.string.hint_home))
        !state.vpn && down -> NoteBanner(stringResource(R.string.hint_vpn))
        else -> return
    }
    Gap()
}

/** The home server, the VPN and the Wi-Fi, each with a dot and in words. */
@Composable
private fun ConnectionCard(state: ShareUi) {
    val c = AppTheme.colors
    val server = state.server
    CardGroup(
        listOf(
            {
                when {
                    server.state == ServerCheck.State.OK ->
                        StatusRow(c.good, R.string.check_server, stringResource(R.string.check_server_ok, server.name, server.latency.toInt()))
                    server.state == ServerCheck.State.NOT_PAIRED -> StatusRow(c.failed, R.string.check_server, stringResource(R.string.check_unpaired))
                    state.serverAnswers -> StatusRow(c.good, R.string.check_server, state.status?.serverName.orEmpty())
                    server.state == ServerCheck.State.DOWN -> StatusRow(c.failed, R.string.check_server, stringResource(R.string.check_server_down))
                    else -> StatusRow(c.idle, R.string.check_server, stringResource(R.string.check_server_checking))
                }
            },
            {
                when {
                    state.vpn -> StatusRow(c.good, R.string.check_vpn, stringResource(R.string.check_connected))
                    state.serverAnswers -> StatusRow(c.idle, R.string.check_vpn, stringResource(R.string.check_vpn_not_needed))
                    else -> StatusRow(c.warning, R.string.check_vpn, stringResource(R.string.check_not_connected))
                }
            },
            {
                if (state.wifi != null) {
                    StatusRow(c.good, R.string.check_wifi, state.wifi.network)
                } else {
                    StatusRow(c.failed, R.string.check_wifi, stringResource(R.string.check_not_connected))
                }
            },
            state.status?.speed?.let(::formatSpeed)?.takeIf { it.isNotEmpty() }?.let { speed ->
                { CardRow(stringResource(R.string.share_speed), null) { Value(speed) } }
            },
        ),
    )
}

@Composable
private fun StatusRow(dot: Color, name: Int, value: String) = CardRow(stringResource(name), null, leading = { Dot(dot) }) { Value(value) }

/** What a row says on its right. */
@Composable
private fun Value(text: String) = Text(text, style = MaterialTheme.typography.bodySmall, color = AppTheme.colors.muted)

@Composable
private fun DeviceCards(state: ShareUi, actions: ShareActions) {
    var unpairing by remember { mutableStateOf(false) }
    val settings = state.settings
    CardGroup(
        listOf(
            {
                Column(Modifier.padding(16.dp)) {
                    OutlinedTextField(
                        value = settings.relayName,
                        onValueChange = actions::setRelayName,
                        label = { Text(stringResource(R.string.pair_name)) },
                        supportingText = { Text(stringResource(R.string.settings_name_note)) },
                        singleLine = true,
                        modifier = Modifier.fillMaxWidth(),
                    )
                }
            },
            { SpaceRow(settings.cacheGigabytes, state.status, actions) },
            {
                val server = settings.pairing
                Column {
                    CardRow(stringResource(R.string.settings_paired_with, server?.name.orEmpty().ifEmpty { "StreamBox" }), server?.server?.removePrefix("http://"))
                    Row(Modifier.padding(start = 4.dp, bottom = 8.dp)) {
                        LinkButton(onClick = actions::pairAgain) { Text(stringResource(R.string.pair_again)) }
                        LinkButton(onClick = { unpairing = true }, color = AppTheme.colors.dangerText) { Text(stringResource(R.string.unpair)) }
                    }
                }
            },
        ),
    )

    val others = settings.autoShare.filter { it != state.wifi }
    if (others.isNotEmpty()) {
        GroupName(stringResource(R.string.auto_share_networks))
        CardGroup(
            others.map { other ->
                {
                    CardRow(other.network, null) {
                        IconButton(onClick = { actions.forgetAutoShare(other) }) {
                            Icon(painterResource(R.drawable.ic_close), contentDescription = stringResource(R.string.remove), tint = AppTheme.colors.muted)
                        }
                    }
                }
            },
        )
    }

    val events = state.status?.events.orEmpty()
    if (events.isNotEmpty()) {
        GroupName(stringResource(R.string.share_events))
        CardGroup(
            listOf {
                Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                    for (line in events.takeLast(8).asReversed()) {
                        Text(line, style = MaterialTheme.typography.bodySmall, color = AppTheme.colors.muted)
                    }
                }
            },
        )
    }

    if (unpairing) {
        AlertDialog(
            onDismissRequest = { unpairing = false },
            title = { Text(stringResource(R.string.unpair_title)) },
            text = { Text(stringResource(R.string.unpair_text)) },
            confirmButton = {
                DangerButton(onClick = {
                    unpairing = false
                    actions.unpair()
                }) { Text(stringResource(R.string.unpair)) }
            },
            dismissButton = { QuietButton(onClick = { unpairing = false }) { Text(stringResource(R.string.cancel)) } },
        )
    }
}

/** How much space videos may take, and how much they do. */
@OptIn(ExperimentalMaterial3Api::class) // Slider's track
@Composable
private fun SpaceRow(chosen: Int, status: RelayStatus?, actions: ShareActions) {
    var gigabytes by remember(chosen) { mutableFloatStateOf(chosen.toFloat()) }
    val c = AppTheme.colors
    val colors = SliderDefaults.colors(
        thumbColor = c.blueInk, activeTrackColor = c.blueInk, inactiveTrackColor = c.line,
        activeTickColor = Color.Transparent, inactiveTickColor = Color.Transparent,
    )
    Column(Modifier.padding(horizontal = 16.dp, vertical = 12.dp)) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Text(stringResource(R.string.settings_cache), style = MaterialTheme.typography.titleSmall, modifier = Modifier.weight(1f))
            Text(stringResource(R.string.settings_cache_size, gigabytes.toInt()), style = MaterialTheme.typography.labelLarge, color = c.link)
        }
        status?.let {
            Text(stringResource(R.string.share_cached, formatSize(it.cached), it.ready), style = MaterialTheme.typography.bodySmall, color = c.muted)
        }
        Slider(
            value = gigabytes,
            onValueChange = { gigabytes = it },
            onValueChangeFinished = { actions.setCacheGigabytes(gigabytes.toInt()) },
            valueRange = 2f..64f,
            steps = 30,
            colors = colors,
            track = { SliderDefaults.Track(it, colors = colors, drawStopIndicator = null) },
        )
    }
}

// Auto-share starts a foreground service from the background, which Android
// allows only to apps it does not optimise for battery. A sideloaded app,
// so the Play policy on this permission does not apply.
@SuppressLint("BatteryLife")
private fun askToRunInBackground(context: Context) {
    val intent = Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, "package:${context.packageName}".toUri())
    runCatching { context.startActivity(intent) }
}
