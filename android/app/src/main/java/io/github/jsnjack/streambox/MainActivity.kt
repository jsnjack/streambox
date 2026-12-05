package io.github.jsnjack.streambox

import android.content.Intent
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.viewModels
import io.github.jsnjack.streambox.ui.AppViewModel
import io.github.jsnjack.streambox.ui.StreamBoxApp
import io.github.jsnjack.streambox.ui.StreamBoxTheme

class MainActivity : ComponentActivity() {
    private val model: AppViewModel by viewModels()

    override fun onCreate(savedInstanceState: Bundle?) {
        enableEdgeToEdge()
        super.onCreate(savedInstanceState)
        if (savedInstanceState == null) handle(intent)
        setContent {
            StreamBoxTheme { StreamBoxApp(model) }
        }
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        handle(intent)
    }

    /** streambox://pair links from the server's pairing page, and "tap to share" from a notification or the tile. */
    private fun handle(intent: Intent?) {
        when {
            intent?.action == Intent.ACTION_VIEW && intent.data?.scheme == "streambox" -> model.openPairing(intent.data)
            intent?.action == ACTION_SHARE -> model.shareRequested.value = true
        }
    }

    companion object {
        const val ACTION_SHARE = "io.github.jsnjack.streambox.action.OPEN_SHARE"
    }
}
