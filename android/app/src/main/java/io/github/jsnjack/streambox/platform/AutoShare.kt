package io.github.jsnjack.streambox.platform

import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import io.github.jsnjack.streambox.app
import io.github.jsnjack.streambox.core.Log

/**
 * Starts sharing when the device joins a Wi-Fi the user chose to share
 * with automatically. Android delivers the network callback as a
 * broadcast, so this works without the app running; the registration is
 * renewed after a reboot or an update.
 */
object AutoShare {
    const val ACTION_NETWORK = "io.github.jsnjack.streambox.action.NETWORK"

    private fun pendingIntent(context: Context): PendingIntent = PendingIntent.getBroadcast(
        context, 0, Intent(context, AutoShareReceiver::class.java).setAction(ACTION_NETWORK),
        // Mutable: Android adds the network to the intent. The intent is explicit.
        PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_MUTABLE,
    )

    /** Registers for Wi-Fi changes while there is a network to share with automatically. */
    fun sync(context: Context) {
        val settings = context.app.settings.value
        val connectivity = context.getSystemService(ConnectivityManager::class.java)
        val intent = pendingIntent(context)
        runCatching { connectivity.unregisterNetworkCallback(intent) }
        if (settings.pairing == null || settings.autoShare.isEmpty()) return
        val request = NetworkRequest.Builder().addTransportType(NetworkCapabilities.TRANSPORT_WIFI).build()
        connectivity.registerNetworkCallback(request, intent)
    }

    /** Starts sharing when the current Wi-Fi is one to share with automatically. */
    fun check(context: Context) {
        if (Sharing.state.value.mode == Mode.SHARE) return
        val settings = context.app.settings.value
        if (settings.pairing == null || settings.autoShare.isEmpty()) return
        val networks = Networks(context)
        // The callback can arrive before the Wi-Fi has its address.
        var local: LocalNetwork? = null
        for (attempt in 0 until 5) {
            local = networks.snapshot().local
            if (local != null) break
            Thread.sleep(1000)
        }
        if (local == null || settings.autoShare.none { it == local.identity }) return
        Log.info("relay: auto-share on ${local.cidr}")
        if (!LocalNetworkAccess.granted(context)) {
            Notifications.tapToShare(context, local)
            return
        }
        try {
            Sharing.start(context, Mode.SHARE)
        } catch (e: IllegalStateException) {
            // ForegroundServiceStartNotAllowedException: the user has to tap.
            Notifications.tapToShare(context, local)
        }
    }
}

class AutoShareReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        when (intent.action) {
            Intent.ACTION_BOOT_COMPLETED, Intent.ACTION_MY_PACKAGE_REPLACED -> AutoShare.sync(context)
            AutoShare.ACTION_NETWORK -> {
                val pending = goAsync()
                Thread({
                    try {
                        AutoShare.check(context)
                    } finally {
                        pending.finish()
                    }
                }, "auto-share").start()
            }
        }
    }
}
