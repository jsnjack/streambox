package io.github.jsnjack.streambox.platform

import android.app.PendingIntent
import android.content.Intent
import android.os.Build
import android.service.quicksettings.Tile
import android.service.quicksettings.TileService
import io.github.jsnjack.streambox.MainActivity
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.app
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.launch

/** A Quick Settings tile that starts and stops sharing with the TVs on this Wi-Fi. */
class ShareTileService : TileService() {
    private var job: Job? = null

    override fun onStartListening() {
        job = CoroutineScope(Dispatchers.Main.immediate).launch { Sharing.state.collect(::show) }
    }

    override fun onStopListening() {
        job?.cancel()
        job = null
    }

    override fun onClick() {
        if (Sharing.state.value.mode == Mode.SHARE) {
            Sharing.stop(this)
            return
        }
        if (app.settings.value.pairing == null || !LocalNetworkAccess.granted(this)) {
            openApp()
            return
        }
        try {
            Sharing.start(this, Mode.SHARE)
        } catch (e: IllegalStateException) {
            openApp()
        }
    }

    private fun openApp() {
        val intent = Intent(this, MainActivity::class.java).setAction(MainActivity.ACTION_SHARE).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            startActivityAndCollapse(PendingIntent.getActivity(this, 0, intent, PendingIntent.FLAG_IMMUTABLE))
        } else {
            @Suppress("DEPRECATION", "StartActivityAndCollapseDeprecated")
            startActivityAndCollapse(intent)
        }
    }

    private fun show(state: SharingState) {
        val tile = qsTile ?: return
        val sharing = state.mode == Mode.SHARE
        tile.state = if (sharing) Tile.STATE_ACTIVE else Tile.STATE_INACTIVE
        tile.label = getString(R.string.tile_label)
        tile.subtitle = if (sharing) state.network?.cidr ?: getString(R.string.tile_on) else getString(R.string.tile_off)
        tile.updateTile()
    }
}
