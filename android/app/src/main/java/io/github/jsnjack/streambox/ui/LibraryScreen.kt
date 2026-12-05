package io.github.jsnjack.streambox.ui

import android.annotation.SuppressLint
import android.content.Context
import android.content.Intent
import android.view.View
import android.view.ViewGroup
import android.webkit.WebChromeClient
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import androidx.activity.compose.BackHandler
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.padding
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.core.net.toUri
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.platform.Mode

/**
 * Keeps one WebView for the app's life, so switching tabs keeps the page
 * and the video playing in it, and its fullscreen view.
 */
class WebHolder {
    var view: WebView? = null
    var base: String? = null
    var fullscreen by mutableStateOf<View?>(null)
    var hideFullscreen: (() -> Unit)? = null
    var canGoBack by mutableStateOf(false)

    fun destroy() {
        view?.destroy()
        view = null
    }
}

/**
 * The server's web UI: the library, its player and Play on TV. Through the
 * relay while sharing, so Play on TV finds the TVs on this Wi-Fi; straight
 * from the server otherwise.
 */
@Composable
fun LibraryScreen(model: AppViewModel, holder: WebHolder, modifier: Modifier = Modifier) {
    val context = LocalContext.current
    val settings by model.settings.collectAsStateWithLifecycle()
    val sharing by model.sharing.collectAsStateWithLifecycle()
    val status by model.status.collectAsStateWithLifecycle()
    val port = sharing.relay?.port ?: 0
    val base = when {
        sharing.mode == Mode.SHARE && status?.running == true && port > 0 -> "http://127.0.0.1:$port"
        else -> settings.pairing?.server
    }
    if (base == null) {
        Text(stringResource(R.string.library_unavailable), modifier.padding(20.dp), style = MaterialTheme.typography.bodyMedium)
        return
    }
    val web = holder.view ?: createWebView(context, holder).also { holder.view = it }
    LaunchedEffect(base) {
        if (holder.base != base) {
            holder.base = base
            web.loadUrl("$base/ui")
        }
    }
    BackHandler(enabled = holder.fullscreen != null || holder.canGoBack) {
        if (holder.fullscreen != null) holder.hideFullscreen?.invoke() else web.goBack()
    }
    Box(modifier.fillMaxSize()) {
        AndroidView(factory = { web.detach() }, modifier = Modifier.fillMaxSize())
        holder.fullscreen?.let { custom ->
            AndroidView(factory = { custom.detach() }, modifier = Modifier.fillMaxSize().background(Color.Black))
        }
    }
}

private fun <T : View> T.detach(): T = apply { (parent as? ViewGroup)?.removeView(this) }

// The web UI and its player are JavaScript; resume positions, volume and
// the quality choice live in its localStorage.
@SuppressLint("SetJavaScriptEnabled")
private fun createWebView(context: Context, holder: WebHolder) = WebView(context).apply {
    settings.javaScriptEnabled = true
    settings.domStorageEnabled = true
    settings.mediaPlaybackRequiresUserGesture = false
    webViewClient = object : WebViewClient() {
        override fun doUpdateVisitedHistory(view: WebView, url: String?, isReload: Boolean) {
            holder.canGoBack = view.canGoBack()
        }

        override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean {
            val scheme = request.url.scheme
            if (scheme == "http" || scheme == "https") return false
            runCatching { view.context.startActivity(Intent(Intent.ACTION_VIEW, request.url)) }
            return true
        }
    }
    webChromeClient = object : WebChromeClient() {
        override fun onShowCustomView(view: View, callback: CustomViewCallback) {
            holder.fullscreen = view
            holder.hideFullscreen = { callback.onCustomViewHidden() }
        }

        override fun onHideCustomView() {
            holder.fullscreen = null
            holder.hideFullscreen = null
        }
    }
    // Downloads open in the browser, which saves them.
    setDownloadListener { url, _, _, _, _ ->
        runCatching { context.startActivity(Intent(Intent.ACTION_VIEW, url.toUri()).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)) }
    }
}
