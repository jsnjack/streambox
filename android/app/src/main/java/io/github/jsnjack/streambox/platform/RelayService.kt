package io.github.jsnjack.streambox.platform

import android.annotation.SuppressLint
import android.app.ForegroundServiceStartNotAllowedException
import android.app.NotificationManager
import android.app.Service
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.wifi.WifiManager
import android.os.Build
import android.os.IBinder
import android.os.PowerManager
import android.os.storage.StorageManager
import androidx.core.app.ServiceCompat
import io.github.jsnjack.streambox.BuildConfig
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.app
import io.github.jsnjack.streambox.core.Log
import io.github.jsnjack.streambox.core.Relay
import io.github.jsnjack.streambox.core.RelayConfig
import io.github.jsnjack.streambox.core.RelayStatus
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.File
import java.io.IOException

private const val ACTIVE_MS = 10 * 60_000L
private const val WIFI_GRACE_MS = 15_000L
private const val DONE_AFTER_MS = 30_000L

/**
 * Runs the relay as a foreground service: shares the server with the TVs on
 * this Wi-Fi (type connectedDevice), or only downloads videos to keep (type
 * dataSync). Holds the multicast lock so the TVs' searches arrive, and a
 * partial wake lock while TVs or downloads are active. Stops when the Wi-Fi
 * it shares with goes away.
 */
class RelayService : Service() {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)

    // Starts and stops one at a time: two relays must never share the cache.
    @OptIn(ExperimentalCoroutinesApi::class)
    private val lifecycle = Dispatchers.IO.limitedParallelism(1)
    private var relay: Relay? = null
    private var mode: Mode? = null
    private var network: LocalNetwork? = null
    private var generation = 0
    private val jobs = ArrayList<Job>()
    private var multicastLock: WifiManager.MulticastLock? = null
    private var wifiLock: WifiManager.WifiLock? = null
    private lateinit var wakeLock: PowerManager.WakeLock
    private var lastActivity = 0L
    private var lastEvent: String? = null
    private var shownText = ""
    private var doneSince = 0L

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        wakeLock = getSystemService(PowerManager::class.java)
            .newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "StreamBox:relay")
            .apply { setReferenceCounted(false) }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val wanted = when (intent?.action) {
            ACTION_STOP -> {
                finish(null)
                return START_NOT_STICKY
            }
            ACTION_DOWNLOAD -> Mode.DOWNLOAD
            else -> Mode.SHARE
        }
        // Sharing also downloads the videos to keep, so it takes precedence.
        val next = if (mode == Mode.SHARE) Mode.SHARE else wanted
        // Android requires startForeground after every startForegroundService.
        if (!goForeground(next)) return START_NOT_STICKY
        if (next != mode) begin(next)
        return START_NOT_STICKY
    }

    private fun goForeground(mode: Mode): Boolean {
        val type = if (mode == Mode.SHARE) {
            ServiceInfo.FOREGROUND_SERVICE_TYPE_CONNECTED_DEVICE
        } else {
            ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC
        }
        val notification = Notifications.sharing(this, mode, network, relay?.status?.value, app.settings.value.pinned.size)
        return try {
            ServiceCompat.startForeground(this, Notifications.SHARING_ID, notification, type)
            true
        } catch (e: Exception) {
            if (Build.VERSION.SDK_INT < Build.VERSION_CODES.S || e !is ForegroundServiceStartNotAllowedException) throw e
            Log.warn("relay: Android refused to start sharing from the background")
            Networks(this).snapshot().local?.let { Notifications.tapToShare(this, it) }
            stopSelf()
            false
        }
    }

    private fun begin(wanted: Mode) {
        val settings = app.settings.value
        val pairing = settings.pairing ?: return finish(getString(R.string.stopped_not_paired))
        var local: LocalNetwork? = null
        if (wanted == Mode.SHARE) {
            if (!LocalNetworkAccess.granted(this)) return finish(getString(R.string.stopped_no_permission))
            local = Networks(this).snapshot().local ?: return finish(getString(R.string.stopped_no_wifi))
        }
        val old = relay
        cancelJobs()
        releaseLocks()
        relay = null
        mode = wanted
        network = local
        val started = ++generation
        Notifications.cancelAlert(this)
        Sharing.set(SharingState(mode = wanted, network = local))
        if (local != null) acquireLocks()
        scope.launch {
            val result = withContext(lifecycle) {
                old?.stop()
                runCatching {
                    val shared = local?.let { it.shared ?: throw IOException("the Wi-Fi interface is gone") }
                    val dir = File(noBackupFilesDir, "relay")
                    Relay(
                        RelayConfig(
                            pairing = pairing,
                            name = settings.relayName,
                            version = BuildConfig.VERSION_NAME,
                            network = shared,
                            cacheDir = dir,
                            cacheLimit = cacheLimit(dir, settings.cacheGigabytes, allocatable(dir)),
                            bindToNetwork = { socket -> local?.network?.bindSocket(socket) },
                            bindDatagram = { socket -> local?.network?.bindSocket(socket) },
                        ),
                    ).also { it.start() }
                }
            }
            val started2 = result.getOrNull()
            if (started != generation) {
                // Stopped or restarted meanwhile.
                started2?.let { r -> launch(lifecycle) { r.stop() } }
                return@launch
            }
            if (started2 == null) {
                Log.warn("relay: start: ${result.exceptionOrNull()?.message}")
                finish(getString(R.string.stopped_failed, result.exceptionOrNull()?.message.orEmpty()))
                return@launch
            }
            relay = started2
            Sharing.update { it.copy(relay = started2) }
            follow(started2, wanted, local)
        }
    }

    /** Follows the relay, the videos to keep and, when sharing, the Wi-Fi. */
    private fun follow(relay: Relay, mode: Mode, local: LocalNetwork?) {
        jobs += scope.launch { relay.status.collect { onStatus(it, mode) } }
        jobs += scope.launch {
            app.settings.flow.map { it.pinned }.distinctUntilChanged().collect {
                relay.setPinned(it)
                doneSince = 0
            }
        }
        if (local != null) {
            val networks = Networks(this)
            jobs += scope.launch {
                networks.changes().collect {
                    if (local.sameAs(withContext(Dispatchers.IO) { networks.snapshot().local })) return@collect
                    // A short drop of the same Wi-Fi does not stop sharing.
                    delay(WIFI_GRACE_MS)
                    if (!local.sameAs(withContext(Dispatchers.IO) { networks.snapshot().local })) {
                        finish(getString(R.string.stopped_wifi_changed))
                    }
                }
            }
        }
    }

    private fun onStatus(status: RelayStatus, mode: Mode) {
        status.fatal?.let { return finish(it) }
        val now = System.currentTimeMillis()
        val event = status.events.lastOrNull()
        if (event != lastEvent) {
            lastEvent = event
            lastActivity = now
        }
        val busy = relay?.cache?.busy == true
        if (busy || status.tvs.isNotEmpty() || now - lastActivity < ACTIVE_MS) {
            // Renewed with every update; it lapses by itself if updates stop.
            wakeLockAcquire(ACTIVE_MS)
        } else if (wakeLock.isHeld) {
            wakeLock.release()
        }
        val pinned = app.settings.value.pinned
        val notification = Notifications.sharing(this, mode, network, status, pinned.size)
        val text = notification.extras.getCharSequence(android.app.Notification.EXTRA_TEXT)?.toString().orEmpty()
        if (text != shownText) {
            shownText = text
            if (notificationsAllowed(this)) getSystemService(NotificationManager::class.java).notify(Notifications.SHARING_ID, notification)
        }
        if (mode == Mode.DOWNLOAD) {
            // Done once nothing has downloaded for a while: everything is
            // here, or the rest is gone from the server or out of reach.
            if (busy) {
                doneSince = 0
            } else if (doneSince == 0L) {
                doneSince = now
            } else if (now - doneSince > DONE_AFTER_MS) {
                val ready = pinned.count { it in status.readyIds }
                val message = if (ready == pinned.size) {
                    resources.getQuantityString(R.plurals.download_done, ready, ready)
                } else {
                    getString(R.string.download_partial, ready, pinned.size)
                }
                finish(message, alert = pinned.isNotEmpty())
            }
        }
    }

    @SuppressLint("WakelockTimeout") // It has one: ACTIVE_MS, renewed while active.
    private fun wakeLockAcquire(timeout: Long) = wakeLock.acquire(timeout)

    private fun acquireLocks() {
        val wifi = applicationContext.getSystemService(WifiManager::class.java)
        multicastLock = wifi.createMulticastLock("StreamBox").apply {
            setReferenceCounted(false)
            acquire()
        }
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            // Keeps Wi-Fi out of power saving while sharing; Android 14 made this lock a no-op.
            @Suppress("DEPRECATION")
            wifiLock = wifi.createWifiLock(WifiManager.WIFI_MODE_FULL_HIGH_PERF, "StreamBox").apply {
                setReferenceCounted(false)
                acquire()
            }
        }
    }

    private fun releaseLocks() {
        multicastLock?.takeIf { it.isHeld }?.release()
        multicastLock = null
        wifiLock?.takeIf { it.isHeld }?.release()
        wifiLock = null
        if (::wakeLock.isInitialized && wakeLock.isHeld) wakeLock.release()
    }

    private fun cancelJobs() {
        jobs.forEach { it.cancel() }
        jobs.clear()
    }

    /** Stops the relay and the service; [reason] says why when nobody asked. */
    private fun finish(reason: String?, alert: Boolean = reason != null) {
        generation++
        cancelJobs()
        releaseLocks()
        val old = relay
        relay = null
        mode = null
        network = null
        Sharing.set(SharingState(stopped = reason))
        if (reason != null && alert) Notifications.alert(this, reason)
        ServiceCompat.stopForeground(this, ServiceCompat.STOP_FOREGROUND_REMOVE)
        scope.launch {
            // The cache saves on stop; the service stays until it has.
            withContext(lifecycle) { old?.stop() }
            if (mode == null) stopSelf()
        }
    }

    /** Free space for the cache, counting cached data Android would clear for it. */
    private fun allocatable(dir: File): Long {
        dir.mkdirs()
        val storage = getSystemService(StorageManager::class.java)
        return runCatching { storage.getAllocatableBytes(storage.getUuidForPath(dir)) }.getOrDefault(dir.usableSpace)
    }

    override fun onTimeout(startId: Int, fgsType: Int) {
        // Android 15 limits dataSync services to six hours a day.
        finish(getString(R.string.stopped_time_limit))
    }

    override fun onDestroy() {
        val old = relay
        relay = null
        if (old != null) Thread({ old.stop() }, "relay-stop").start()
        releaseLocks()
        scope.cancel()
        if (Sharing.state.value.mode != null) Sharing.set(SharingState())
        super.onDestroy()
    }

    companion object {
        const val ACTION_SHARE = "io.github.jsnjack.streambox.action.SHARE"
        const val ACTION_DOWNLOAD = "io.github.jsnjack.streambox.action.DOWNLOAD"
        const val ACTION_STOP = "io.github.jsnjack.streambox.action.STOP"

        /** The configured size, kept 2 GB under what the disk can hold besides the cache itself. */
        fun cacheLimit(dir: File, gigabytes: Int, free: Long): Long {
            val used = dir.listFiles()?.filter { it.name.endsWith(".data") }?.sumOf { it.length() } ?: 0
            val fits = free + used - (2L shl 30)
            return minOf(gigabytes.toLong() shl 30, fits).coerceAtLeast(1L shl 30)
        }
    }
}
