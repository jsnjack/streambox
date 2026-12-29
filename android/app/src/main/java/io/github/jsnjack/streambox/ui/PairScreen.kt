package io.github.jsnjack.streambox.ui

import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.layout.wrapContentWidth
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardCapitalization
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.core.FoundServer
import io.github.jsnjack.streambox.platform.LocalNetworkAccess

/** What the pairing page's controls do. */
interface PairActions {
    /** Looks for servers on this Wi-Fi, asking for the permission it needs first. */
    fun search()

    /** Pairs with a server found on this Wi-Fi, without a code. */
    fun pairWith(server: FoundServer)

    /** Pairs with the server at the address typed in. */
    fun pair()

    /** Changes what is typed in. */
    fun edit(change: (PairUi) -> PairUi)

    /** Leaves the page. */
    fun close()
}

/**
 * Pairs this device with the home server: at home with one tap on a server
 * found on this Wi-Fi, or else by its address and a code from its Away page.
 */
@Composable
fun PairScreen(model: AppViewModel, form: PairUi, canCancel: Boolean, modifier: Modifier = Modifier) {
    val context = LocalContext.current
    val permission = rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
        if (granted) model.searchServers() else model.searchDenied()
    }
    val actions = object : PairActions {
        override fun search() = if (LocalNetworkAccess.granted(context)) model.searchServers() else permission.launch(LocalNetworkAccess.PERMISSION)
        override fun pairWith(server: FoundServer) = model.pairWith(server)
        override fun pair() = model.pair()
        override fun edit(change: (PairUi) -> PairUi) = model.editPairing(change)
        override fun close() = model.closePairing()
    }
    LaunchedEffect(Unit) { if (!form.searched) actions.search() }
    PairPage(form, canCancel, actions, modifier)
}

/** The pairing page itself. */
@Composable
fun PairPage(form: PairUi, canCancel: Boolean, actions: PairActions, modifier: Modifier = Modifier) {
    Column(
        // The page hands its size down as the minimum; wrapContentWidth lets the cap apply.
        modifier.fillMaxSize().verticalScroll(rememberScrollState()).padding(horizontal = 24.dp)
            .wrapContentWidth(Alignment.CenterHorizontally).widthIn(max = COLUMN_MAX_WIDTH).fillMaxWidth().padding(bottom = 32.dp),
    ) {
        Box(Modifier.height(TITLE_AIR), contentAlignment = Alignment.CenterStart) {
            if (canCancel) BackLink(stringResource(R.string.app_name), actions::close)
        }
        PageTitle(stringResource(R.string.pair_title), stringResource(R.string.pair_intro), Modifier.padding(start = 16.dp))
        form.error?.let {
            Gap(16.dp)
            ErrorBanner(stringResource(R.string.pair_failed), it)
        }

        GroupName(stringResource(R.string.pair_found_title))
        CardGroup(foundRows(form, actions))

        GroupName(stringResource(R.string.pair_name))
        FormCard {
            OutlinedTextField(
                value = form.name,
                onValueChange = { value -> actions.edit { it.copy(name = value) } },
                supportingText = { Text(stringResource(R.string.pair_name_hint, form.name.ifBlank { "…" })) },
                singleLine = true,
                keyboardOptions = KeyboardOptions(imeAction = ImeAction.Done),
                modifier = Modifier.fillMaxWidth(),
            )
        }

        GroupName(stringResource(R.string.pair_manual_title))
        FormCard {
            Text(stringResource(R.string.pair_manual_intro), style = MaterialTheme.typography.bodySmall, color = AppTheme.colors.muted)
            OutlinedTextField(
                value = form.server,
                onValueChange = { value -> actions.edit { it.copy(server = value) } },
                label = { Text(stringResource(R.string.pair_server)) },
                placeholder = { Text(stringResource(R.string.pair_server_hint)) },
                singleLine = true,
                keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri, imeAction = ImeAction.Next),
                modifier = Modifier.fillMaxWidth(),
            )
            OutlinedTextField(
                value = form.code,
                onValueChange = { value -> actions.edit { it.copy(code = value.trim()) } },
                label = { Text(stringResource(R.string.pair_code)) },
                singleLine = true,
                keyboardOptions = KeyboardOptions(capitalization = KeyboardCapitalization.Characters, imeAction = ImeAction.Done),
                modifier = Modifier.fillMaxWidth(),
            )
            Row(horizontalArrangement = Arrangement.spacedBy(12.dp), verticalAlignment = Alignment.CenterVertically) {
                QuietButton(onClick = actions::pair, enabled = !form.busy && form.server.isNotBlank()) { Text(stringResource(R.string.pair_button)) }
                if (form.busy) Busy()
            }
        }
    }
}

/** The servers that answered, or how the search goes. */
@Composable
private fun foundRows(form: PairUi, actions: PairActions): List<@Composable () -> Unit> {
    val again: @Composable () -> Unit = {
        LinkButton(onClick = actions::search, modifier = Modifier.padding(horizontal = 4.dp)) {
            Text(stringResource(R.string.pair_search_again))
        }
    }
    val servers = form.found.map<FoundServer, @Composable () -> Unit> { server ->
        {
            CardRow(server.name, server.url.removePrefix("http://"), leading = { Dot(AppTheme.colors.good) }) {
                PrimaryButton(onClick = { actions.pairWith(server) }, enabled = !form.busy) { Text(stringResource(R.string.pair_button)) }
            }
        }
    }
    val problem = form.problem
    return when {
        form.searching -> servers + { CardRow(stringResource(R.string.pair_searching), form.network.ifEmpty { null }, leading = { Busy() }) }
        problem != null -> listOf(
            { CardRow(stringResource(problem.title), stringResource(problem.advice), leading = { Dot(AppTheme.colors.failed) }) }, again,
        )
        servers.isNotEmpty() -> servers + again
        form.searched -> listOf(
            {
                CardRow(
                    stringResource(R.string.pair_none_found), stringResource(R.string.pair_none_found_advice, form.network),
                    leading = { Dot(AppTheme.colors.idle) },
                )
            },
            again,
        )
        else -> listOf(again)
    }
}

/** A card of text fields. */
@Composable
internal fun FormCard(content: @Composable () -> Unit) {
    Column(
        Modifier.fillMaxWidth().clip(CardShape).background(AppTheme.colors.card).padding(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) { content() }
}
