package io.github.jsnjack.streambox.ui

import android.annotation.SuppressLint
import android.content.Intent
import android.provider.Settings
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Card
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Slider
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.unit.dp
import androidx.core.net.toUri
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.platform.Mode
import io.github.jsnjack.streambox.platform.Networks
import io.github.jsnjack.streambox.platform.Sharing
import io.github.jsnjack.streambox.platform.formatSize
import io.github.jsnjack.streambox.platform.formatSpeed
import io.github.jsnjack.streambox.platform.ignoresBatteryOptimizations

/** The checks, the share switch, what the relay does, auto-share and this device's settings. */
@Composable
fun ShareScreen(model: AppViewModel, onShare: () -> Unit, modifier: Modifier = Modifier) {
    val context = LocalContext.current
    val settings by model.settings.collectAsStateWithLifecycle()
    val sharing by model.sharing.collectAsStateWithLifecycle()
    val status by model.status.collectAsStateWithLifecycle()
    val network by model.network.collectAsStateWithLifecycle()
    val server by model.server.collectAsStateWithLifecycle()
    val local = network.local
    val home = local != null && Networks.clash(local, server.address)
    val shareOn = sharing.mode == Mode.SHARE

    Column(
        modifier.fillMaxSize().verticalScroll(rememberScrollState()).padding(16.dp),
        verticalArrangement = Arrangement.spacedBy(16.dp),
    ) {
        Card(Modifier.fillMaxWidth()) {
            Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(stringResource(R.string.checks_title), style = MaterialTheme.typography.titleMedium)
                val reachable = server.state == ServerCheck.State.OK || status?.serverReachable == true
                when (server.state) {
                    ServerCheck.State.OK -> Check(Level.GOOD, stringResource(R.string.check_server_ok, server.name, server.latency.toInt()))
                    ServerCheck.State.NOT_PAIRED -> Check(Level.BAD, stringResource(R.string.check_server_unpaired))
                    ServerCheck.State.DOWN -> Check(if (reachable) Level.GOOD else Level.BAD, stringResource(R.string.check_server_down))
                    else -> Check(Level.WAIT, stringResource(R.string.check_server_checking))
                }
                Check(if (network.vpn) Level.GOOD else Level.WARN, stringResource(if (network.vpn) R.string.check_vpn_on else R.string.check_vpn_off))
                if (local != null) {
                    Check(Level.GOOD, stringResource(R.string.check_wifi, local.cidr))
                } else {
                    Check(Level.BAD, stringResource(R.string.check_wifi_none))
                }
                val hint = when {
                    server.state == ServerCheck.State.NOT_PAIRED -> R.string.hint_repair
                    local == null -> R.string.hint_wifi
                    home && server.state == ServerCheck.State.OK -> R.string.hint_home
                    home && server.state == ServerCheck.State.DOWN -> R.string.hint_clash
                    !network.vpn && server.state == ServerCheck.State.DOWN -> R.string.hint_vpn
                    else -> null
                }
                hint?.let { Text(stringResource(it), style = MaterialTheme.typography.bodySmall) }
                if (server.state == ServerCheck.State.NOT_PAIRED) {
                    TextButton(onClick = { model.openPairing() }) { Text(stringResource(R.string.pair_again)) }
                }
            }
        }

        Card(Modifier.fillMaxWidth()) {
            Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(
                        stringResource(if (sharing.mode == Mode.DOWNLOAD) R.string.share_switch_download else R.string.share_switch),
                        style = MaterialTheme.typography.titleMedium,
                        modifier = Modifier.weight(1f),
                    )
                    Switch(
                        checked = sharing.mode != null,
                        onCheckedChange = { on -> if (on) onShare() else Sharing.stop(context) },
                        enabled = sharing.mode != null || (local != null && !(home && server.state == ServerCheck.State.OK)),
                    )
                }
                sharing.stopped?.let { Text(it, color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall) }
                val current = status
                if (shareOn && current != null) {
                    if (current.announcedName.isNotEmpty()) {
                        Text(stringResource(R.string.share_tvs_see, current.announcedName))
                    }
                    if (current.address.isNotEmpty()) {
                        SelectionContainer {
                            Text(stringResource(R.string.share_browser, "http://${current.address}/ui"), fontFamily = FontFamily.Monospace)
                        }
                    }
                    current.announceError?.let { Text(it, color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall) }
                }
                if (current != null) {
                    formatSpeed(current.speed).takeIf { it.isNotEmpty() }?.let { Text(stringResource(R.string.share_speed, it)) }
                    Text(stringResource(R.string.share_cached, formatSize(current.cached), current.ready))
                    if (shareOn) {
                        if (current.tvs.isEmpty()) {
                            Text(stringResource(R.string.share_no_tvs), style = MaterialTheme.typography.bodySmall)
                        } else {
                            Text(pluralStringResource(R.plurals.tvs_watching, current.watching, current.watching))
                            for (tv in current.tvs) {
                                Text(
                                    if (tv.playing != null) "${tv.name}  ·  ${tv.playing}" else "${tv.name}  ·  ${tv.address}",
                                    style = MaterialTheme.typography.bodySmall,
                                )
                            }
                        }
                    }
                    if (current.events.isNotEmpty()) {
                        HorizontalDivider()
                        Text(stringResource(R.string.share_events), style = MaterialTheme.typography.labelLarge)
                        for (line in current.events.takeLast(8).asReversed()) {
                            Text(line, style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace)
                        }
                    }
                }
            }
        }

        Card(Modifier.fillMaxWidth()) {
            Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                val here = local?.identity
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(stringResource(R.string.auto_share), style = MaterialTheme.typography.titleMedium, modifier = Modifier.weight(1f))
                    Switch(checked = here != null && here in settings.autoShare, onCheckedChange = model::setAutoShare, enabled = here != null)
                }
                Text(stringResource(R.string.auto_share_note), style = MaterialTheme.typography.bodySmall)
                val others = settings.autoShare.filter { it != here }
                if (others.isNotEmpty()) {
                    Text(stringResource(R.string.auto_share_networks), style = MaterialTheme.typography.labelLarge)
                    for (other in others) {
                        Row(verticalAlignment = Alignment.CenterVertically) {
                            Text(other.network, modifier = Modifier.weight(1f), fontFamily = FontFamily.Monospace)
                            IconButton(onClick = { model.forgetAutoShare(other) }) {
                                Icon(painterResource(R.drawable.ic_close), contentDescription = stringResource(R.string.remove))
                            }
                        }
                    }
                }
                if (settings.autoShare.isNotEmpty() && !ignoresBatteryOptimizations(context)) {
                    Text(stringResource(R.string.auto_share_battery), style = MaterialTheme.typography.bodySmall, color = CheckColors.warn)
                    TextButton(onClick = { askToRunInBackground(context) }) { Text(stringResource(R.string.auto_share_battery_button)) }
                }
            }
        }

        Card(Modifier.fillMaxWidth()) {
            Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(stringResource(R.string.settings_title), style = MaterialTheme.typography.titleMedium)
                OutlinedTextField(
                    value = settings.relayName,
                    onValueChange = model::setRelayName,
                    label = { Text(stringResource(R.string.pair_name)) },
                    supportingText = { Text(stringResource(R.string.settings_name_note)) },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                var gigabytes by remember(settings.cacheGigabytes) { mutableFloatStateOf(settings.cacheGigabytes.toFloat()) }
                Text(stringResource(R.string.settings_cache, gigabytes.toInt()))
                Slider(
                    value = gigabytes,
                    onValueChange = { gigabytes = it },
                    onValueChangeFinished = { model.setCacheGigabytes(gigabytes.toInt()) },
                    valueRange = 2f..64f,
                    steps = 30,
                )
                Text(
                    stringResource(R.string.settings_paired_with, settings.pairing?.name.orEmpty().ifEmpty { settings.pairing?.server.orEmpty() }),
                    style = MaterialTheme.typography.bodySmall,
                )
                Row {
                    TextButton(onClick = { model.openPairing() }) { Text(stringResource(R.string.pair_again)) }
                    Spacer(Modifier.width(8.dp))
                    TextButton(onClick = model::unpair) { Text(stringResource(R.string.unpair), color = CheckColors.bad) }
                }
            }
        }
    }
}

private enum class Level(val mark: String, val color: Color?) {
    GOOD("✓", CheckColors.good),
    WARN("!", CheckColors.warn),
    BAD("✗", CheckColors.bad),
    WAIT("…", null),
}

@Composable
private fun Check(level: Level, text: String) {
    Row(verticalAlignment = Alignment.Top) {
        Text(level.mark, color = level.color ?: MaterialTheme.colorScheme.onSurfaceVariant, modifier = Modifier.width(24.dp))
        Text(text)
    }
}

// Auto-share starts a foreground service from the background, which Android
// allows only to apps it does not optimise for battery. A sideloaded app,
// so the Play policy on this permission does not apply.
@SuppressLint("BatteryLife")
private fun askToRunInBackground(context: android.content.Context) {
    val intent = Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, "package:${context.packageName}".toUri())
    runCatching { context.startActivity(intent) }
}
