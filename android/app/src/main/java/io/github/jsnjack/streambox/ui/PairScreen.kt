package io.github.jsnjack.streambox.ui

import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardCapitalization
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.platform.LocalNetworkAccess

/**
 * Pairs this device with the home server: at home with one tap on a server
 * found on this Wi-Fi, or else by its address and a code from its Away page.
 */
@Composable
fun PairScreen(model: AppViewModel, form: PairUi, canCancel: Boolean, modifier: Modifier = Modifier) {
    val context = LocalContext.current
    val permission = rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
        if (granted) model.searchServers() else model.say(R.string.permission_denied)
    }

    fun search() {
        if (LocalNetworkAccess.granted(context)) model.searchServers() else permission.launch(LocalNetworkAccess.PERMISSION)
    }
    LaunchedEffect(Unit) { if (!form.searched) search() }

    Column(
        modifier.fillMaxSize().verticalScroll(rememberScrollState()).padding(20.dp),
        verticalArrangement = Arrangement.spacedBy(16.dp),
    ) {
        Text(stringResource(R.string.pair_title), style = MaterialTheme.typography.headlineSmall)
        Text(stringResource(R.string.pair_intro), style = MaterialTheme.typography.bodyMedium)
        OutlinedTextField(
            value = form.name,
            onValueChange = { value -> model.editPairing { it.copy(name = value) } },
            label = { Text(stringResource(R.string.pair_name)) },
            supportingText = { Text(stringResource(R.string.pair_name_hint, form.name.ifBlank { "…" })) },
            singleLine = true,
            keyboardOptions = KeyboardOptions(imeAction = ImeAction.Done),
            modifier = Modifier.fillMaxWidth(),
        )

        Text(stringResource(R.string.pair_found_title), style = MaterialTheme.typography.titleMedium)
        when {
            form.searching -> Row(horizontalArrangement = Arrangement.spacedBy(12.dp), verticalAlignment = Alignment.CenterVertically) {
                CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp)
                Text(stringResource(R.string.pair_searching))
            }
            form.found.isEmpty() && form.searched -> Text(stringResource(R.string.pair_none_found), style = MaterialTheme.typography.bodyMedium)
            else -> for (server in form.found) {
                Button(onClick = { model.pairWith(server) }, enabled = !form.busy, modifier = Modifier.fillMaxWidth()) {
                    Text(stringResource(R.string.pair_with, server.name, server.url.removePrefix("http://")))
                }
            }
        }
        if (!form.searching) TextButton(onClick = ::search) { Text(stringResource(R.string.pair_search_again)) }

        Text(stringResource(R.string.pair_manual_title), style = MaterialTheme.typography.titleMedium)
        Text(stringResource(R.string.pair_manual_intro), style = MaterialTheme.typography.bodyMedium)
        OutlinedTextField(
            value = form.server,
            onValueChange = { value -> model.editPairing { it.copy(server = value) } },
            label = { Text(stringResource(R.string.pair_server)) },
            placeholder = { Text(stringResource(R.string.pair_server_hint)) },
            singleLine = true,
            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri, imeAction = ImeAction.Next),
            modifier = Modifier.fillMaxWidth(),
        )
        OutlinedTextField(
            value = form.code,
            onValueChange = { value -> model.editPairing { it.copy(code = value.trim()) } },
            label = { Text(stringResource(R.string.pair_code)) },
            singleLine = true,
            keyboardOptions = KeyboardOptions(capitalization = KeyboardCapitalization.Characters, imeAction = ImeAction.Done),
            modifier = Modifier.fillMaxWidth(),
        )
        form.error?.let { Text(it, color = MaterialTheme.colorScheme.error) }
        Row(horizontalArrangement = Arrangement.spacedBy(12.dp), verticalAlignment = Alignment.CenterVertically) {
            OutlinedButton(onClick = model::pair, enabled = !form.busy && form.server.isNotBlank()) {
                Text(stringResource(R.string.pair_button))
            }
            if (form.busy) CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp)
            if (canCancel) TextButton(onClick = model::closePairing) { Text(stringResource(R.string.cancel)) }
        }
    }
}
