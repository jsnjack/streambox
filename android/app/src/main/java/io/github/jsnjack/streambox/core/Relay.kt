package io.github.jsnjack.streambox.core

import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.update
import java.io.File
import java.io.IOException
import java.net.DatagramSocket
import java.net.Inet4Address
import java.net.InetAddress
import java.net.NetworkInterface
import java.net.Socket
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import java.util.concurrent.Executors
import java.util.concurrent.ScheduledExecutorService
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicLong

private const val STATE_EVERY_S = 5L
private const val HELLO_EVERY_S = 30L
private const val REPORT_EVERY_S = 10L
private const val PROBE_EVERY_S = 15 * 60L
private const val CLIENT_FORGET_MS = 30 * 60_000L
private const val PROXY_BODY_LIMIT = 4 shl 20

/** The network the relay shares the server with, such as her Wi-Fi. */
data class SharedNetwork(val iface: NetworkInterface, val address: Inet4Address, val prefixLength: Int) {
    private val mask = if (prefixLength == 0) 0 else -1 shl (32 - prefixLength)
    private fun bits(addr: Inet4Address) = addr.address.fold(0) { acc, b -> (acc shl 8) or (b.toInt() and 0xff) }

    fun contains(addr: InetAddress): Boolean = addr is Inet4Address && bits(addr) and mask == bits(address) and mask

    val cidr: String
        get() {
            val network = bits(address) and mask
            return "${network ushr 24 and 0xff}.${network ushr 16 and 0xff}.${network ushr 8 and 0xff}.${network and 0xff}/$prefixLength"
        }
}

class RelayConfig(
    val pairing: Pairing,
    /** How the TVs see this relay: "<server> (via <name>)". */
    val name: String,
    val version: String,
    /** The TVs' network; null only downloads (Take with you at home). */
    val network: SharedNetwork?,
    val port: Int = 8080,
    /** Holds the read-ahead cache; null sends videos straight through. */
    val cacheDir: File? = null,
    val cacheLimit: Long = 16L shl 30,
    /** Binds sockets to TVs to the shared network, past a VPN that takes all traffic. */
    val bindToNetwork: (Socket) -> Unit = {},
    /** The same for SSDP's UDP sockets. */
    val bindDatagram: (DatagramSocket) -> Unit = {},
    /** Serves requests from these addresses too; tests use loopback only. */
    val allowLoopback: Boolean = true,
    val announce: Boolean = true,
)

/** What the relay is doing, for the app's screens and notification. */
data class RelayStatus(
    val running: Boolean = false,
    val serverReachable: Boolean = false,
    val serverName: String = "",
    val announcedName: String = "",
    val address: String = "",
    val network: String = "",
    val speed: Double = 0.0,
    val latency: Double = 0.0,
    val tvs: List<HelloTv> = emptyList(),
    val cached: Long = 0,
    val ready: Int = 0,
    val readyIds: Set<String> = emptySet(),
    val progress: Map<String, Float> = emptyMap(),
    val announceError: String? = null,
    val fatal: String? = null,
    val events: List<String> = emptyList(),
) {
    val watching: Int get() = tvs.count { it.playing != null }
}

/**
 * Shows the server to the TVs on one network: announces it there,
 * forwards the TVs' requests through the VPN, serves videos from the
 * read-ahead cache, answers event subscriptions and drives the TVs for
 * Play on TV. The same protocol as `streambox relay`.
 */
class Relay(private val config: RelayConfig) {
    private val threads = Executors.newCachedThreadPool { runnable ->
        Thread(runnable, "relay").apply { isDaemon = true }
    }
    private val scheduler: ScheduledExecutorService = Executors.newScheduledThreadPool(2) { runnable ->
        Thread(runnable, "relay-loop").apply { isDaemon = true }
    }
    val upstream = Upstream(config.pairing, config.name)
    private val local = HttpClient(connectTimeout = 5_000, readTimeout = 10_000, bind = config.bindToNetwork)
    val cache: ReadAheadCache? = config.cacheDir?.let { ReadAheadCache(it, config.cacheLimit, upstream) }
    private val subs = Subscriptions(local, threads)
    private val finder = Finder(local, threads, { config.network?.iface }, { searchRenderers(it, bind = config.bindDatagram) })

    // TVs fetch videos from this device's address on their network: the
    // route towards them may lead into a VPN that takes all traffic.
    val tv = TvApi(finder, Controller(local), RemoteLibrary(upstream, cache), { port }, ::prepare,
        localAddress = { host -> config.network?.address?.hostAddress ?: TvApi.routeAddress(host) },
        // Play on TV's buffer: the cache downloads the original, and the TV
        // waits until the rest can arrive before playback reaches it.
        hold = { id, media -> cache?.hold(id, media.duration, upstream.speed) ?: 0L })
    private val server = HttpServer(threads, ::handle)
    private var announcer: SsdpAnnouncer? = null
    private val updateID = AtomicLong(0)
    private val clients = HashMap<String, Client>()
    private val clock = SimpleDateFormat("HH:mm", Locale.getDefault())

    @Volatile
    private var state = ServerState()

    @Volatile
    var port = 0
        private set

    private val mutableStatus = MutableStateFlow(RelayStatus())
    val status: StateFlow<RelayStatus> = mutableStatus

    private class Client(var name: String, var seen: Long, var playing: String? = null)

    private val location get() = "http://${config.network?.address?.hostAddress}:$port/device.xml"

    /**
     * Starts sharing. The server need not answer yet: the relay keeps
     * trying, and TVs see it once it does.
     */
    fun start() {
        cache?.onPlay = ::notePlaying
        val network = config.network
        if (network != null) {
            port = listen()
            val address = "${network.address.hostAddress}:$port"
            mutableStatus.update { it.copy(running = true, address = address, network = network.cidr) }
            scheduler.scheduleWithFixedDelay(::hello, 2, HELLO_EVERY_S, TimeUnit.SECONDS)
            say("sharing on $address")
        } else {
            mutableStatus.update { it.copy(running = true) }
        }
        cache?.start()
        scheduler.scheduleWithFixedDelay(::followState, 0, STATE_EVERY_S, TimeUnit.SECONDS)
        scheduler.scheduleWithFixedDelay(::report, REPORT_EVERY_S, REPORT_EVERY_S, TimeUnit.SECONDS)
        scheduler.scheduleWithFixedDelay(::probeIfIdle, 1, PROBE_EVERY_S, TimeUnit.SECONDS)
        scheduler.scheduleWithFixedDelay(::housekeeping, 2, 2, TimeUnit.SECONDS)
    }

    /** Listens on the configured port, or the next free one of nine after it. */
    private fun listen(): Int {
        var last: IOException? = null
        for (candidate in config.port until config.port + 10) {
            try {
                return server.start(candidate)
            } catch (e: IOException) {
                last = e
            }
        }
        throw IOException("No free port from ${config.port}: ${last?.message}")
    }

    /** Stops sharing: byebye to the TVs, and the cache saved. */
    fun stop() {
        scheduler.shutdownNow()
        announcer?.stop()
        server.close()
        tv.close()
        // What the TVs read since the last report still counts as watching.
        if (upstream.downSince == 0L) runCatching { report() }
        cache?.stop()
        threads.shutdownNow()
        local.close()
        upstream.client.close()
        mutableStatus.update { it.copy(running = false) }
    }

    private fun followState() {
        val wasDown = upstream.downSince
        try {
            apply(upstream.state())
            if (wasDown != 0L) say("home server back")
            mutableStatus.update { it.copy(serverReachable = true, latency = upstream.latency) }
        } catch (e: NotPairedException) {
            say("the server disconnected this relay")
            mutableStatus.update { it.copy(serverReachable = false, fatal = e.message) }
        } catch (e: IOException) {
            if (wasDown == 0L) say("home server unreachable: videos already here still play")
            mutableStatus.update { it.copy(serverReachable = false) }
        }
    }

    private fun apply(next: ServerState) {
        val old = state
        state = next
        if (old.uuid.isEmpty() && next.uuid.isNotEmpty() && config.announce && config.network != null) startAnnouncing(next)
        if (old.uuid.isNotEmpty() && old.uuid != next.uuid) {
            Log.info("relay: the server's identity changed")
            announcer?.let { announcer -> threads.execute { announcer.updateIdentity(next.uuid, location) } }
        }
        if (updateID.getAndSet(next.updateID) != next.updateID) subs.notifyAll(next.updateID)
        mutableStatus.update { it.copy(serverName = config.pairing.name.ifEmpty { next.name }, announcedName = next.name) }
    }

    private fun startAnnouncing(state: ServerState) {
        val ssdp = SsdpAnnouncer(config.network?.iface ?: return, config.bindDatagram)
        try {
            ssdp.start(state.uuid, location)
            announcer = ssdp
            mutableStatus.update { it.copy(announceError = null) }
        } catch (e: IOException) {
            Log.warn("relay: announce: ${e.message}")
            mutableStatus.update { it.copy(announceError = "Another app uses the DLNA port (1900): TVs will not list StreamBox, but their browser can open it.") }
        }
    }

    private fun hello() {
        val network = config.network ?: return
        val stats = cache?.stats()
        val hello = Hello(
            config.version, network.cidr, "${network.address.hostAddress}:$port",
            upstream.speed, upstream.latency, stats?.cached ?: 0, stats?.ready ?: 0, clientList(),
        )
        try {
            apply(upstream.hello(hello))
        } catch (e: IOException) {
            Log.debug("relay: hello: ${e.message}")
        }
    }

    private fun report() {
        val cache = cache ?: return
        val events = cache.takePlayed()
        if (events.isEmpty()) return
        try {
            val answer = upstream.played(events)
            for (title in cache.markFinished(answer.finished)) say("$title  watched to the end ✓")
        } catch (e: IOException) {
            cache.returnPlayed(events)
        }
    }

    private fun probeIfIdle() {
        if (cache?.busy == true) return
        try {
            upstream.probe()
            mutableStatus.update { it.copy(speed = upstream.speed) }
        } catch (e: IOException) {
            Log.debug("relay: speed test: ${e.message}")
        }
    }

    private var ticks = 0

    private fun housekeeping() {
        val cache = cache
        if (cache != null) {
            val sample = cache.sampleSpeed(2.0)
            if (sample > 0) upstream.speed = if (upstream.speed > 0) 0.6 * upstream.speed + 0.4 * sample else sample
            if (++ticks % 5 == 0) {
                cache.sweep()
                cache.save()
            }
            val stats = cache.stats()
            mutableStatus.update {
                it.copy(cached = stats.cached, ready = stats.ready, readyIds = stats.readyIds, progress = stats.progress, speed = upstream.speed, tvs = clientList())
            }
        } else {
            mutableStatus.update { it.copy(speed = upstream.speed, tvs = clientList()) }
        }
    }

    /** Asks the server to report now, such as when a TV arrives. */
    private fun helloSoon() {
        runCatching { scheduler.execute(::hello) }
    }

    fun handle(request: ServerRequest, response: ServerResponse) {
        val remote = request.remote
        if (!(remote.isLoopbackAddress && config.allowLoopback) && config.network?.contains(remote) != true) {
            response.sendText(403, "This StreamBox relay serves only its own network.")
            return
        }
        noteClient(remote, request.headers["User-Agent"].orEmpty())
        val path = request.path
        when {
            adminOnly(path) -> response.sendText(403, "Not available through a relay.")
            path == "/contentdirectory/events" || path == "/connectionmanager/events" -> subs.handle(request, response) { updateID.get() }
            path == "/ui/tv" || path.startsWith("/ui/tv/") -> tv.handle(request, response)
            path.startsWith("/files/") && cache != null && (request.method == "GET" || request.method == "HEAD") &&
                "download" !in request.query -> serveFile(request, response, path.removePrefix("/files/"))
            else -> proxy(request, response)
        }
    }

    private fun serveFile(request: ServerRequest, response: ServerResponse, id: String) {
        val cache = cache ?: return
        val opened = try {
            cache.describeForTv(id)
        } catch (e: IOException) {
            response.sendText(502, "The home server does not answer, and this video is not on the relay yet.")
            return
        }
        if (opened == null) {
            response.sendText(404, "not found")
            return
        }
        for ((name, value) in opened.headers) response.headers[name] = value
        response.headers["Accept-Ranges"] = "bytes"
        val size = opened.size
        val range = parseRange(request.headers["Range"], size)
        if (range == INVALID_RANGE) {
            response.headers["Content-Range"] = "bytes */$size"
            response.send(416)
            return
        }
        val (from, to) = range ?: (0L to size - 1)
        if (range != null) response.headers["Content-Range"] = "bytes $from-$to/$size"
        val out = response.stream(if (range != null) 206 else 200, maxOf(0, to - from + 1))
        if (request.method == "GET" && size > 0) cache.copy(opened, from, to, request.remote.hostAddress.orEmpty(), out)
        out.close()
    }

    private fun proxy(request: ServerRequest, response: ServerResponse) {
        val hasBody = request.headers.has("Content-Length") || request.headers.has("Transfer-Encoding")
        val body = if (hasBody) {
            try {
                request.readBody(PROXY_BODY_LIMIT)
            } catch (e: IOException) {
                response.keepAlive = false
                response.sendText(413, "The request is too large for the relay.")
                return
            }
        } else {
            null
        }
        val headers = Headers()
        for ((name, value) in request.headers) {
            val lower = name.lowercase()
            if (lower in hopByHop || lower.startsWith("x-forwarded-") || lower == "forwarded" || lower.startsWith("x-streambox-") || lower == "content-length") continue
            headers.add(name, value)
        }
        headers["X-Forwarded-For"] = request.remote.hostAddress.orEmpty()
        request.headers["Host"]?.let { headers["X-Forwarded-Host"] = it }
        headers["X-Forwarded-Proto"] = "http"
        upstream.sign(headers)
        val reply = try {
            upstream.client.execute(request.method, upstream.server + request.target, headers, body, readTimeout = 120_000)
        } catch (e: IOException) {
            upstream.noteResult(false)
            response.sendText(502, "The home server does not answer. Is the VPN on this device connected?")
            return
        }
        upstream.noteResult(true)
        reply.use {
            for ((name, value) in it.headers) {
                if (name.lowercase() in hopByHop || name.equals("Content-Length", true)) continue
                response.headers.add(name, value)
            }
            val length = it.headers["Content-Length"]?.toLongOrNull() ?: -1
            val out = response.stream(it.status, if (request.method == "HEAD") length.coerceAtLeast(0) else length)
            val buffer = ByteArray(64 * 1024)
            while (true) {
                val n = it.body.read(buffer)
                if (n < 0) break
                out.write(buffer, 0, n)
                // Streamed replies (playlists, progress) go out as they come.
                if (it.body.available() == 0) out.flush()
            }
            out.close()
        }
    }

    /** Runs before Play on TV: the ▶ Play next fallback, and the first bytes. */
    private fun prepare(id: String) {
        threads.execute { runCatching { upstream.playNext(id) }.onFailure { Log.debug("relay: play next: ${it.message}") } }
        cache?.prepare(id)
    }

    private fun noteClient(addr: InetAddress, userAgent: String) {
        if (addr.isLoopbackAddress) return
        val key = addr.hostAddress.orEmpty()
        val now = System.currentTimeMillis()
        val fresh = synchronized(clients) {
            val known = clients[key]
            val fresh = known == null || now - known.seen > CLIENT_FORGET_MS
            if (known == null) clients[key] = Client(clientName(userAgent), now) else known.seen = now
            clients.entries.removeAll { now - it.value.seen > 2 * CLIENT_FORGET_MS }
            fresh
        }
        if (fresh) {
            say("${label(key)}  browsing")
            helloSoon()
        }
    }

    private fun label(addr: String): String {
        val device = finder.devices(false).firstOrNull { it.host == addr }
        val name = synchronized(clients) {
            clients[addr]?.also { if (device != null) it.name = device.name }?.name
        } ?: device?.name ?: "device"
        return "$name  $addr"
    }

    private fun notePlaying(addr: String, title: String) {
        synchronized(clients) { clients[addr]?.playing = title }
        say("${label(addr)}  playing $title")
        helloSoon()
    }

    private fun clientList(): List<HelloTv> = synchronized(clients) {
        val now = System.currentTimeMillis()
        clients.filter { now - it.value.seen <= 10 * 60_000L }.map { HelloTv(it.key, it.value.name, it.value.playing) }.sortedBy { it.address }
    }

    private fun say(text: String) {
        val line = "${clock.format(Date())}  $text"
        Log.info("relay: $text")
        mutableStatus.update { it.copy(events = (it.events + line).takeLast(30)) }
    }

    /** Sets the videos to keep on this device. */
    fun setPinned(ids: Set<String>) {
        cache?.setPinned(ids)
    }

    /** The server's library, and the cached videos while the server does not answer. */
    private class RemoteLibrary(private val upstream: Upstream, private val cache: ReadAheadCache?) : TvLibrary {
        override fun media(id: String, base: String, quality: String): Media {
            val media = try {
                upstream.media(id, base, quality)
            } catch (e: NotFoundException) {
                throw e
            } catch (e: IOException) {
                return cache?.offlineMedia(id, base) ?: throw e
            }
            return Media(media.url, media.title, media.mime, media.metadata, media.note, media.duration)
        }

        override fun next(id: String): String = try {
            upstream.media(id, INFO_BASE, quality = "original").next
        } catch (e: IOException) {
            if (e is NotFoundException) throw e
            cache?.nextOf(id).orEmpty()
        }
    }

    companion object {
        val INVALID_RANGE = -1L to -1L

        /** What the relay never forwards: the server refuses it to relayed requests anyway. */
        fun adminOnly(path: String) = path in setOf("/ui/delete", "/ui/refresh", "/ui/restart", "/ui/regen-uuid", "/ui/activity") ||
            path.startsWith("/ui/away") || path.startsWith("/relay/")

        /**
         * Parses a single byte range: null for none (or one this does not
         * handle, which gets the whole file), [INVALID_RANGE] when it starts
         * past the end.
         */
        fun parseRange(header: String?, size: Long): Pair<Long, Long>? {
            val spec = header?.trim()?.removePrefix("bytes=")?.takeIf { it != header.trim() } ?: return null
            if (',' in spec) return null
            val start = spec.substringBefore('-').trim()
            val end = spec.substringAfter('-', "").trim()
            if (start.isEmpty()) {
                val suffix = end.toLongOrNull() ?: return null
                if (suffix <= 0) return INVALID_RANGE
                return maxOf(0, size - suffix) to size - 1
            }
            val first = start.toLongOrNull() ?: return null
            if (first >= size) return INVALID_RANGE
            val last = if (end.isEmpty()) size - 1 else (end.toLongOrNull() ?: return null).coerceAtMost(size - 1)
            if (last < first) return null
            return first to last
        }

        /** Guesses what kind of device sent a request, until the TV search knows its name. */
        fun clientName(userAgent: String): String {
            val lower = userAgent.lowercase()
            return when {
                userAgent.isEmpty() -> "device"
                "samsung" in lower || "SEC_HHP" in userAgent || "tizen" in lower -> "Samsung TV"
                "LGE" in userAgent || "webos" in lower -> "LG TV"
                "Android" in userAgent -> "Android device"
                "iPhone" in userAgent || "iPad" in userAgent -> "Apple device"
                "Mozilla/" in userAgent -> "browser"
                else -> userAgent.substringBefore(' ').substringBefore('/').take(24)
            }
        }
    }
}
