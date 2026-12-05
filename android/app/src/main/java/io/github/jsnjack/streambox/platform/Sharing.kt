package io.github.jsnjack.streambox.platform

import android.Manifest
import android.annotation.SuppressLint
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.os.PowerManager
import androidx.core.app.NotificationCompat
import androidx.core.content.ContextCompat
import io.github.jsnjack.streambox.MainActivity
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.core.Relay
import io.github.jsnjack.streambox.core.RelayStatus
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.update
import java.util.Locale

/** What the relay service does: share with TVs, or only download (Take with you at home). */
enum class Mode { SHARE, DOWNLOAD }

data class SharingState(
    /** Null while stopped. */
    val mode: Mode? = null,
    val relay: Relay? = null,
    val network: LocalNetwork? = null,
    /** Why sharing stopped when nobody asked it to. */
    val stopped: String? = null,
)

/** The relay service's state, for the screens and the Quick Settings tile. */
object Sharing {
    private val mutable = MutableStateFlow(SharingState())
    val state: StateFlow<SharingState> = mutable

    internal fun set(state: SharingState) {
        mutable.value = state
    }

    internal fun update(change: (SharingState) -> SharingState) = mutable.update(change)

    /** Starts the relay service; throws IllegalStateException when Android refuses a start from the background. */
    fun start(context: Context, mode: Mode) {
        val action = if (mode == Mode.SHARE) RelayService.ACTION_SHARE else RelayService.ACTION_DOWNLOAD
        ContextCompat.startForegroundService(context, Intent(context, RelayService::class.java).setAction(action))
    }

    fun stop(context: Context) {
        if (mutable.value.mode == null) return
        context.startService(Intent(context, RelayService::class.java).setAction(RelayService.ACTION_STOP))
    }

    fun clearStopped() = mutable.update { it.copy(stopped = null) }
}

/** Android 17 asks the user before an app may talk to devices on the local network. */
object LocalNetworkAccess {
    // Inlined at compile time; asked for and checked only from Android 17.
    @SuppressLint("InlinedApi")
    const val PERMISSION = Manifest.permission.ACCESS_LOCAL_NETWORK
    private const val SINCE_SDK = 37

    val needed: Boolean get() = Build.VERSION.SDK_INT >= SINCE_SDK

    fun granted(context: Context) = !needed || ContextCompat.checkSelfPermission(context, PERMISSION) == PackageManager.PERMISSION_GRANTED
}

fun notificationsAllowed(context: Context) = Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU ||
    ContextCompat.checkSelfPermission(context, Manifest.permission.POST_NOTIFICATIONS) == PackageManager.PERMISSION_GRANTED

fun ignoresBatteryOptimizations(context: Context) =
    context.getSystemService(PowerManager::class.java).isIgnoringBatteryOptimizations(context.packageName)

/** Formats bits per second as "12 Mbps". */
fun formatSpeed(bitsPerSecond: Double): String = when {
    bitsPerSecond <= 0 -> ""
    bitsPerSecond >= 10e6 -> "${(bitsPerSecond / 1e6).toInt()} Mbps"
    bitsPerSecond >= 1e6 -> String.format(Locale.ROOT, "%.1f Mbps", bitsPerSecond / 1e6)
    else -> "${(bitsPerSecond / 1e3).toInt()} kbps"
}

/** Formats bytes as "4.2 GB". */
fun formatSize(bytes: Long): String = when {
    bytes >= 1L shl 30 -> String.format(Locale.ROOT, "%.1f GB", bytes / (1L shl 30).toDouble())
    bytes >= 1L shl 20 -> "${bytes shr 20} MB"
    else -> "${bytes shr 10} KB"
}

object Notifications {
    private const val SHARING = "sharing"
    private const val ALERTS = "alerts"
    const val SHARING_ID = 1
    private const val ALERT_ID = 2

    fun createChannels(context: Context) {
        val manager = context.getSystemService(NotificationManager::class.java)
        manager.createNotificationChannel(
            NotificationChannel(SHARING, context.getString(R.string.channel_sharing), NotificationManager.IMPORTANCE_LOW).apply {
                description = context.getString(R.string.channel_sharing_description)
                setShowBadge(false)
            },
        )
        manager.createNotificationChannel(
            NotificationChannel(ALERTS, context.getString(R.string.channel_alerts), NotificationManager.IMPORTANCE_DEFAULT).apply {
                description = context.getString(R.string.channel_alerts_description)
            },
        )
    }

    private fun openApp(context: Context, action: String? = null): PendingIntent = PendingIntent.getActivity(
        context, if (action == null) 0 else 1,
        Intent(context, MainActivity::class.java).setAction(action).addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP),
        PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
    )

    /** The ongoing notification while the relay runs, with a Stop button. */
    fun sharing(context: Context, mode: Mode, network: LocalNetwork?, status: RelayStatus?, pinned: Int): Notification {
        val stop = PendingIntent.getService(
            context, 0, Intent(context, RelayService::class.java).setAction(RelayService.ACTION_STOP),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )
        val parts = ArrayList<String>()
        val title: String
        if (mode == Mode.SHARE) {
            title = context.getString(R.string.notification_sharing_title)
            network?.let { parts += context.getString(R.string.notification_shared_with, it.cidr) }
            status?.watching?.takeIf { it > 0 }?.let { parts += context.resources.getQuantityString(R.plurals.tvs_watching, it, it) }
        } else {
            title = context.getString(R.string.notification_download_title)
            if (status != null) parts += context.getString(R.string.notification_ready, status.ready.coerceAtMost(pinned), pinned)
        }
        when {
            status == null || !status.running -> parts += context.getString(R.string.notification_starting)
            !status.serverReachable -> parts += context.getString(R.string.notification_server_down)
            status.speed > 0 -> parts += formatSpeed(status.speed)
        }
        return NotificationCompat.Builder(context, SHARING)
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle(title)
            .setContentText(parts.joinToString(" · "))
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setSilent(true)
            .setCategory(NotificationCompat.CATEGORY_SERVICE)
            .setForegroundServiceBehavior(NotificationCompat.FOREGROUND_SERVICE_IMMEDIATE)
            .setContentIntent(openApp(context))
            .addAction(0, context.getString(R.string.action_stop), stop)
            .build()
    }

    /** Says why the relay stopped when nobody asked it to, or that downloads finished. */
    fun alert(context: Context, text: String) {
        if (!notificationsAllowed(context)) return
        val notification = NotificationCompat.Builder(context, ALERTS)
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle(context.getString(R.string.app_name))
            .setContentText(text)
            .setStyle(NotificationCompat.BigTextStyle().bigText(text))
            .setAutoCancel(true)
            .setContentIntent(openApp(context))
            .build()
        context.getSystemService(NotificationManager::class.java).notify(ALERT_ID, notification)
    }

    /** Asks for a tap when Android refuses to start sharing from the background. */
    fun tapToShare(context: Context, network: LocalNetwork) {
        if (!notificationsAllowed(context)) return
        val notification = NotificationCompat.Builder(context, ALERTS)
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle(context.getString(R.string.notification_tap_title))
            .setContentText(context.getString(R.string.notification_tap_text, network.cidr))
            .setAutoCancel(true)
            .setContentIntent(openApp(context, MainActivity.ACTION_SHARE))
            .build()
        context.getSystemService(NotificationManager::class.java).notify(ALERT_ID, notification)
    }

    fun cancelAlert(context: Context) = context.getSystemService(NotificationManager::class.java).cancel(ALERT_ID)
}
