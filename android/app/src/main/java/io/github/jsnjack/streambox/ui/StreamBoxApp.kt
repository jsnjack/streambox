package io.github.jsnjack.streambox.ui

import android.Manifest
import android.os.Build
import android.app.Activity
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.consumeWindowInsets
import androidx.compose.foundation.layout.displayCutout
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.systemBars
import androidx.compose.foundation.layout.union
import androidx.compose.material3.Icon
import androidx.compose.material3.NavigationBar
import androidx.compose.material3.NavigationBarItem
import androidx.compose.material3.NavigationBarItemDefaults
import androidx.compose.material3.NavigationRail
import androidx.compose.material3.NavigationRailItem
import androidx.compose.material3.NavigationRailItemDefaults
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
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.platform.LocalNetworkAccess
import io.github.jsnjack.streambox.platform.Mode
import io.github.jsnjack.streambox.platform.Sharing
import io.github.jsnjack.streambox.platform.notificationsAllowed

internal enum class Tab(val label: Int, val icon: Int) {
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
    val tabs = paired && !pair.visible && !fullscreen
    BoxWithConstraints(Modifier.fillMaxSize()) {
        // A tablet in landscape has its tabs at the side, where they take no height.
        val wide = maxWidth > maxHeight && maxWidth >= 720.dp
        Scaffold(
            contentWindowInsets = WindowInsets.systemBars.union(WindowInsets.displayCutout),
            snackbarHost = { SnackbarHost(snackbar) },
            bottomBar = { if (tabs && !wide) TabBar(tab) { tab = it } },
        ) { padding ->
            val modifier = if (fullscreen) Modifier else Modifier.padding(padding).consumeWindowInsets(padding).imePadding()
            Row(modifier.fillMaxSize()) {
                if (tabs && wide) TabRail(tab) { tab = it }
                Box(Modifier.weight(1f)) {
                    when {
                        !paired || pair.visible -> PairScreen(model, pair, canCancel = paired)
                        tab == Tab.SHARE -> ShareScreen(model, onShare = ::share)
                        tab == Tab.LIBRARY -> LibraryScreen(model, web)
                        else -> TakeScreen(model)
                    }
                }
            }
        }
    }
}

/** The tabs under the page, on a phone or a tablet held upright. */
@Composable
internal fun TabBar(selected: Tab, onSelect: (Tab) -> Unit) {
    val c = AppTheme.colors
    NavigationBar(containerColor = c.card) {
        for (item in Tab.entries) {
            NavigationBarItem(
                selected = selected == item,
                onClick = { onSelect(item) },
                icon = { Icon(painterResource(item.icon), contentDescription = null) },
                label = { Text(stringResource(item.label)) },
                colors = NavigationBarItemDefaults.colors(
                    selectedIconColor = c.link, selectedTextColor = c.link, indicatorColor = c.blueTint,
                    unselectedIconColor = c.muted, unselectedTextColor = c.muted,
                ),
            )
        }
    }
}

/** The tabs beside the page, on a tablet in landscape. */
@Composable
internal fun TabRail(selected: Tab, onSelect: (Tab) -> Unit) {
    val c = AppTheme.colors
    NavigationRail(containerColor = c.card, windowInsets = WindowInsets(0)) {
        Column(
            Modifier.fillMaxHeight().padding(horizontal = 12.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp, Alignment.CenterVertically),
            horizontalAlignment = Alignment.CenterHorizontally,
        ) {
            for (item in Tab.entries) {
                NavigationRailItem(
                    selected = selected == item,
                    onClick = { onSelect(item) },
                    icon = { Icon(painterResource(item.icon), contentDescription = null) },
                    label = { Text(stringResource(item.label)) },
                    colors = NavigationRailItemDefaults.colors(
                        selectedIconColor = c.link, selectedTextColor = c.link, indicatorColor = c.blueTint,
                        unselectedIconColor = c.muted, unselectedTextColor = c.muted,
                    ),
                )
            }
        }
    }
}
