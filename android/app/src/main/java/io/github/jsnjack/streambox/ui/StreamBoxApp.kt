package io.github.jsnjack.streambox.ui

import android.Manifest
import android.os.Build
import android.app.Activity
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.padding
import androidx.compose.material3.Icon
import androidx.compose.material3.NavigationBar
import androidx.compose.material3.NavigationBarItem
import androidx.compose.material3.Scaffold
import androidx.compose.material3.SnackbarHost
import androidx.compose.material3.SnackbarHostState
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.platform.LocalNetworkAccess
import io.github.jsnjack.streambox.platform.Mode
import io.github.jsnjack.streambox.platform.Sharing
import io.github.jsnjack.streambox.platform.notificationsAllowed

private enum class Tab(val label: Int, val icon: Int) {
    SHARE(R.string.tab_share, R.drawable.ic_cast),
    LIBRARY(R.string.tab_library, R.drawable.ic_library),
    TAKE(R.string.tab_take, R.drawable.ic_download),
}

@Composable
fun StreamBoxApp(model: AppViewModel) {
    val context = LocalContext.current
    val resources = LocalResources.current
    val settings by model.settings.collectAsStateWithLifecycle()
    val pair by model.pair.collectAsStateWithLifecycle()
    val shareRequested by model.shareRequested.collectAsStateWithLifecycle()
    var tab by rememberSaveable { mutableStateOf(Tab.SHARE) }
    val snackbar = remember { SnackbarHostState() }
    val web = remember { WebHolder() }
    DisposableEffect(Unit) { onDispose { web.destroy() } }
    val fullscreen = web.fullscreen != null
    val window = (context as? Activity)?.window
    LaunchedEffect(fullscreen) {
        val view = window?.decorView ?: return@LaunchedEffect
        val bars = WindowCompat.getInsetsController(window, view)
        if (fullscreen) {
            bars.systemBarsBehavior = WindowInsetsControllerCompat.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE
            bars.hide(WindowInsetsCompat.Type.systemBars())
        } else {
            bars.show(WindowInsetsCompat.Type.systemBars())
        }
    }

    val permissions = rememberLauncherForActivityResult(ActivityResultContracts.RequestMultiplePermissions()) {
        if (LocalNetworkAccess.granted(context)) {
            runCatching { Sharing.start(context, Mode.SHARE) }
        } else {
            model.say(R.string.permission_denied)
        }
    }

    /** Asks for what sharing needs, then starts it. */
    fun share() {
        val missing = buildList {
            if (!LocalNetworkAccess.granted(context)) add(LocalNetworkAccess.PERMISSION)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU && !notificationsAllowed(context)) add(Manifest.permission.POST_NOTIFICATIONS)
        }
        if (missing.isEmpty()) runCatching { Sharing.start(context, Mode.SHARE) } else permissions.launch(missing.toTypedArray())
    }

    LaunchedEffect(shareRequested, settings.pairing) {
        if (shareRequested && settings.pairing != null) {
            model.shareRequested.value = false
            tab = Tab.SHARE
            share()
        }
    }
    LaunchedEffect(Unit) {
        model.messages.collect { message ->
            val text = when (message) {
                is Message.Text -> message.text
                is Message.Resource -> resources.getString(message.id, *message.args.toTypedArray())
            }
            snackbar.showSnackbar(text)
        }
    }

    val paired = settings.pairing != null
    Scaffold(
        snackbarHost = { SnackbarHost(snackbar) },
        bottomBar = {
            if (paired && !pair.visible && !fullscreen) {
                NavigationBar {
                    for (item in Tab.entries) {
                        NavigationBarItem(
                            selected = tab == item,
                            onClick = { tab = item },
                            icon = { Icon(painterResource(item.icon), contentDescription = null) },
                            label = { Text(stringResource(item.label)) },
                        )
                    }
                }
            }
        },
    ) { padding ->
        val modifier = if (fullscreen) Modifier else Modifier.padding(padding)
        when {
            !paired || pair.visible -> PairScreen(model, pair, canCancel = paired, modifier = modifier)
            tab == Tab.SHARE -> ShareScreen(model, onShare = ::share, modifier = modifier)
            tab == Tab.LIBRARY -> LibraryScreen(model, web, modifier = modifier)
            else -> TakeScreen(model, modifier = modifier)
        }
    }
}
