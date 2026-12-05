package io.github.jsnjack.streambox.core

import kotlinx.serialization.Serializable
import java.io.IOException
import java.net.ConnectException
import java.net.DatagramSocket
import java.net.InetAddress
import java.net.SocketTimeoutException
import java.util.concurrent.Executors
import java.util.concurrent.ScheduledExecutorService
import java.util.concurrent.ScheduledFuture
import java.util.concurrent.TimeUnit

// The web UI's Play on TV endpoints under /ui/tv, the same JSON as the Go
// renderer.API, so the web UI's tv.js works through the Android relay:
//
//   GET  /ui/tv          the TVs found ({"tvs":[…],"searching":bool}); ?refresh=1 searches again
//   POST /ui/tv/play     {"tv":id,"id":video,"next":bool,"quality":""|"lower"} loads and plays a video
//   POST /ui/tv/control  {"tv":id,"action":"pause|resume|stop|seek|volume|next|start|lower","value":n}
//   GET  /ui/tv/status   what each TV playing a video from here is doing
//
// On a VPN slower than the video, Play on TV buffers the original: the
// session shows BUFFERING with startsIn seconds, and starts the TV when the
// read-ahead cache is far enough ahead. start (play now) and lower (play a
// converted stream now) end the wait early.

/** Asks [TvLibrary.media] for a converted stream that fits the link, instead of waiting for the buffer. */
const val QUALITY_LOWER = "lower"

private const val START_GRACE_MS = 20_000L
private const val END_MARGIN = 30.0
private const val STOPPED_LINGER_MS = 10_000L
private const val UNREACHABLE_MS = 30_000L
private const val VOLUME_EVERY = 5

/** Shorter buffer waits are left to prepare, which waits up to 15 s for the first bytes anyway. */
internal const val HOLD_MINIMUM_MS = 15_000L

/** A session waiting for the buffer checks it on every this many polls. */
private const val HOLD_EVERY = 5

/** The library side of Play on TV: the server, through the relay. */
interface TvLibrary {
    /**
     * Describes a video with its links under [base]: the original for
     * [quality] "", or for [QUALITY_LOWER] a converted stream that fits the
     * link. Throws [NotFoundException].
     */
    fun media(id: String, base: String, quality: String = ""): Media

    /** The video to play after [id], or "" for none. */
    fun next(id: String): String
}

@Serializable
data class TvInfo(val id: String, val name: String, val model: String, val samsung: Boolean)

@Serializable
data class TvList(val tvs: List<TvInfo>, val searching: Boolean)

@Serializable
data class SessionView(
    val tv: String,
    val tvName: String,
    val samsung: Boolean,
    val id: String,
    val title: String,
    val state: String,
    val position: Double,
    val duration: Double,
    val volume: Int,
    val next: Boolean,
    val message: String? = null,
    /** While [state] is BUFFERING: seconds until the TV starts. */
    val startsIn: Double? = null,
)

@Serializable
private data class SessionList(val sessions: List<SessionView>)

@Serializable
private data class PlayRequest(val tv: String = "", val id: String = "", val next: Boolean = false, val quality: String = "")

@Serializable
private data class ControlRequest(val tv: String = "", val action: String = "", val value: Double = 0.0)

@Serializable
data class Failure(val error: String, val hint: String? = null)

@Serializable
private data class PlayAnswer(val title: String, val note: String = "", val startsIn: Double? = null)

/** What Play on TV did: [media] is playing, or starts in [startsInMs] once buffered. */
data class Played(val media: Media, val startsInMs: Long)

/** Thrown when a wait that is already over is asked to end. */
class NotHoldingException : IOException("the video is no longer waiting to start")

class TvApi(
    val finder: Finder,
    private val control: Controller,
    private val library: TvLibrary,
    private val port: () -> Int,
    /** Runs before a video goes to a TV, so its first bytes are ready. */
    private val prepare: (String) -> Unit = {},
    private val localAddress: (String) -> String = ::routeAddress,
    private val pollMs: Long = 1000,
    /**
     * Keeps a video downloading for a TV about to play it, and returns how
     * many milliseconds the TV should wait so that playback does not catch
     * up with the download (0: at once). The relay asks its read-ahead cache.
     */
    private val hold: (String, Media) -> Long = { _, _ -> 0L },
) {
    private class Session(
        val device: Device,
        @Volatile var id: String,
        @Volatile var media: Media,
        @Volatile var next: Boolean,
    ) {
        val title get() = media.title

        /** Waiting for the buffer before sending [media]; claimed under the session's lock. */
        @Volatile var holding = false
        @Volatile var startAt = 0L

        /** The TV refused the video after the wait. */
        @Volatile var failed = false
        @Volatile var status = TvStatus("TRANSITIONING")
        @Volatile var volume = -1
        @Volatile var message: String? = null
        @Volatile var started = System.currentTimeMillis()
        @Volatile var stopped = 0L
        @Volatile var lastOk = System.currentTimeMillis()
        var polls = 0
        var task: ScheduledFuture<*>? = null
    }

    private val sessions = HashMap<String, Session>()
    private val scheduler: ScheduledExecutorService = Executors.newScheduledThreadPool(2) { runnable ->
        Thread(runnable, "tv-sessions").apply { isDaemon = true }
    }

    fun handle(request: ServerRequest, response: ServerResponse) {
        when (request.path.trimEnd('/')) {
            "/ui/tv" -> devices(request, response)
            "/ui/tv/play" -> play(request, response)
            "/ui/tv/control" -> control(request, response)
            "/ui/tv/status" -> if (method(request, response, "GET")) reply(response, 200, SessionList.serializer(), SessionList(sessions()))
            else -> reply(response, 404, Failure.serializer(), Failure("not found"))
        }
    }

    private fun <T> reply(response: ServerResponse, status: Int, serializer: kotlinx.serialization.KSerializer<T>, value: T) {
        response.headers["Cache-Control"] = "no-store"
        response.send(status, json.encodeToString(serializer, value).toByteArray(), "application/json")
    }

    private fun method(request: ServerRequest, response: ServerResponse, want: String): Boolean {
        if (request.method == want) return true
        response.headers["Allow"] = want
        reply(response, 405, Failure.serializer(), Failure("method not allowed"))
        return false
    }

    private fun devices(request: ServerRequest, response: ServerResponse) {
        if (!method(request, response, "GET")) return
        val refresh = request.query["refresh"] == "1"
        if (refresh) finder.refresh()
        val tvs = finder.devices(refresh).map { TvInfo(it.id, it.name, it.model, it.samsung) }
        reply(response, 200, TvList.serializer(), TvList(tvs, finder.searching))
    }

    /**
     * Plays a video on a TV and follows it there, as the web UI's Play on
     * TV does. With [quality] "" a video that must buffer first waits for
     * it: then [Played.startsInMs] says how long.
     */
    fun play(device: Device, id: String, next: Boolean, quality: String = ""): Played {
        val media = describe(device, id, quality)
        if (quality.isEmpty()) {
            val wait = holdFor(id, media)
            if (wait > 0) {
                startSession(device, id, media, next, wait)
                Log.info("relay: buffering ${media.title} for ${device.name}, starts in ${wait / 1000} s")
                return Played(media, wait)
            }
        }
        send(device, id, media)
        startSession(device, id, media, next, 0)
        return Played(media, 0)
    }

    private fun play(request: ServerRequest, response: ServerResponse) {
        if (!method(request, response, "POST")) return
        val body = runCatching { json.decodeFromString(PlayRequest.serializer(), String(request.readBody(4096))) }.getOrNull()
        if (body == null || body.quality !in setOf("", QUALITY_LOWER)) {
            reply(response, 400, Failure.serializer(), Failure("invalid request"))
            return
        }
        val device = finder.get(body.tv)
        if (device == null) {
            reply(response, 404, Failure.serializer(), Failure("That TV is no longer on the network.", "Search for TVs again."))
            return
        }
        try {
            val played = play(device, body.id, body.next, body.quality)
            val startsIn = if (played.startsInMs > 0) played.startsInMs / 1000.0 else null
            reply(response, 200, PlayAnswer.serializer(), PlayAnswer(played.media.title, played.media.note, startsIn))
        } catch (e: Exception) {
            Log.warn("relay: play on ${device.name}: ${e.message}")
            val (status, failure) = explain(device, e)
            reply(response, status, Failure.serializer(), failure)
        }
    }

    /** Describes a video with links the TV can reach. */
    private fun describe(device: Device, id: String, quality: String): Media {
        val host = device.host.ifEmpty { throw IOException("the TV has no address") }
        return library.media(id, "http://${localAddress(host)}:${port()}", quality)
    }

    /** How long a TV should wait for a video to buffer, or 0 to start now. */
    private fun holdFor(id: String, media: Media): Long = hold(id, media).takeIf { it >= HOLD_MINIMUM_MS } ?: 0L

    /** Gets a video's first bytes ready and plays it on the TV. */
    private fun send(device: Device, id: String, media: Media) {
        prepare(id)
        control.play(device, media)
        Log.info("relay: playing ${media.title} on ${device.name}" + if (media.note.isEmpty()) "" else ": ${media.note}")
    }

    private fun startSession(device: Device, id: String, media: Media, next: Boolean, waitMs: Long) {
        val session = Session(device, id, media, next)
        if (waitMs > 0) {
            session.holding = true
            session.startAt = System.currentTimeMillis() + waitMs
        }
        synchronized(sessions) {
            sessions.put(device.id, session)?.task?.cancel(false)
            session.task = scheduler.scheduleWithFixedDelay({ follow(session) }, pollMs, pollMs, TimeUnit.MILLISECONDS)
        }
    }

    private fun end(session: Session) {
        synchronized(sessions) {
            if (sessions[session.device.id] === session) sessions.remove(session.device.id)
        }
        session.task?.cancel(false)
    }

    /** Polls the TV, and plays the next video when one ends and the session asks for it. */
    private fun follow(session: Session) {
        val polls = session.polls++
        if (session.failed) {
            if (System.currentTimeMillis() - session.stopped > STOPPED_LINGER_MS) end(session)
            return
        }
        if (session.holding) {
            if (polls % HOLD_EVERY == 0) waitForBuffer(session)
            return
        }
        val status = try {
            control.status(session.device)
        } catch (e: Exception) {
            if (System.currentTimeMillis() - session.lastOk > UNREACHABLE_MS) {
                Log.info("relay: ${session.device.name} stopped answering")
                end(session)
            }
            return
        }
        if (polls % VOLUME_EVERY == 0) runCatching { control.volume(session.device) }.onSuccess { session.volume = it }
        val now = System.currentTimeMillis()
        val previous = session.status
        session.lastOk = now
        session.status = status
        val playing = status.state == "PLAYING" || status.state == "PAUSED_PLAYBACK" || status.state == "TRANSITIONING"
        if (playing) {
            session.stopped = 0
            session.message = null
        } else if (session.stopped == 0L) {
            session.stopped = now
        }
        val starting = now - session.started < START_GRACE_MS
        val ended = !playing && !starting && previous.duration > 0 && previous.position >= previous.duration - END_MARGIN
        val gone = !playing && !starting && now - session.stopped > STOPPED_LINGER_MS
        if (ended && session.next) {
            if (!playNext(session)) end(session)
            return
        }
        if (ended || gone) end(session)
    }

    /** Asks the cache again, and starts the TV once the wait is over. */
    private fun waitForBuffer(session: Session) {
        val wait = holdFor(session.id, session.media)
        if (wait > 0) {
            session.startAt = System.currentTimeMillis() + wait
            return
        }
        try {
            startHeld(session, "")
        } catch (e: NotHoldingException) {
            // Started from the web UI or the app meanwhile.
        } catch (e: Exception) {
            Log.warn("relay: play on ${session.device.name} after buffering: ${e.message}")
            val (_, failure) = explain(session.device, e)
            session.holding = false
            session.message = listOfNotNull(failure.error, failure.hint).joinToString(" ")
            session.status = TvStatus("STOPPED")
            session.stopped = System.currentTimeMillis()
            session.failed = true
        }
    }

    /** Ends a session's wait: sends the held video, or with [quality] a converted one. On failure it waits on. */
    private fun startHeld(session: Session, quality: String): Media {
        synchronized(session) {
            if (!session.holding) throw NotHoldingException()
            session.holding = false
        }
        try {
            val media = if (quality.isEmpty()) session.media else describe(session.device, session.id, quality)
            send(session.device, session.id, media)
            session.media = media
            session.started = System.currentTimeMillis()
            session.stopped = 0
            session.status = TvStatus("TRANSITIONING")
            return media
        } catch (e: Exception) {
            session.holding = true
            throw e
        }
    }

    /** Sends the next episode, or holds it while it buffers; false when the session ends. */
    private fun playNext(session: Session): Boolean {
        val nextId = runCatching { library.next(session.id) }.getOrNull().orEmpty()
        if (nextId.isEmpty()) return false
        return try {
            val media = describe(session.device, nextId, "")
            val wait = holdFor(nextId, media)
            session.id = nextId
            session.media = media
            session.status = TvStatus("TRANSITIONING")
            session.stopped = 0
            session.message = null
            if (wait > 0) {
                session.startAt = System.currentTimeMillis() + wait
                session.holding = true
                Log.info("relay: buffering the next episode, ${media.title}, starts in ${wait / 1000} s")
                return true
            }
            send(session.device, nextId, media)
            session.started = System.currentTimeMillis()
            true
        } catch (e: Exception) {
            Log.warn("relay: next episode on ${session.device.name}: ${e.message}")
            false
        }
    }

    fun sessions(): List<SessionView> = synchronized(sessions) {
        val now = System.currentTimeMillis()
        sessions.values.map {
            if (it.holding) {
                SessionView(it.device.id, it.device.name, it.device.samsung, it.id, it.title, "BUFFERING",
                    0.0, it.media.duration, it.volume, it.next, it.message, maxOf(0L, it.startAt - now) / 1000.0)
            } else {
                SessionView(it.device.id, it.device.name, it.device.samsung, it.id, it.title, it.status.state,
                    it.status.position, it.status.duration, it.volume, it.next, it.message)
            }
        }
    }

    private fun control(request: ServerRequest, response: ServerResponse) {
        if (!method(request, response, "POST")) return
        val body = runCatching { json.decodeFromString(ControlRequest.serializer(), String(request.readBody(4096))) }.getOrNull()
        if (body == null) {
            reply(response, 400, Failure.serializer(), Failure("invalid request"))
            return
        }
        val session = synchronized(sessions) { sessions[body.tv] }
        val device = session?.device ?: finder.get(body.tv)
        if (device == null) {
            reply(response, 404, Failure.serializer(), Failure("That TV is no longer on the network."))
            return
        }
        if (session != null && session.holding && body.action !in setOf("start", "lower", "next")) {
            // Nothing of ours plays on the TV yet: stop only ends the wait.
            if (body.action == "stop") {
                end(session)
                response.send(200, "{}".toByteArray(), "application/json")
            } else {
                reply(response, 409, Failure.serializer(), Failure("The video has not started yet."))
            }
            return
        }
        if (body.action == "start" || body.action == "lower") {
            if (session == null) {
                reply(response, 409, Failure.serializer(), Failure("The video is no longer waiting to start."))
                return
            }
            try {
                val media = startHeld(session, if (body.action == "lower") QUALITY_LOWER else "")
                reply(response, 200, PlayAnswer.serializer(), PlayAnswer(media.title, media.note))
            } catch (e: NotHoldingException) {
                reply(response, 409, Failure.serializer(), Failure("The video has already started."))
            } catch (e: Exception) {
                val (status, failure) = explain(device, e)
                reply(response, status, Failure.serializer(), failure)
            }
            return
        }
        try {
            when (body.action) {
                "pause" -> control.pause(device)
                "resume" -> control.resume(device)
                "stop" -> {
                    control.stop(device)
                    session?.let(::end)
                }
                "seek" -> try {
                    control.seek(device, body.value)
                } catch (e: UpnpException) {
                    session?.message = "This TV cannot seek from here; use its remote."
                    throw e
                }
                "volume" -> {
                    control.setVolume(device, body.value.toInt())
                    session?.volume = body.value.toInt()
                }
                "next" -> session?.next = body.value != 0.0
                else -> {
                    reply(response, 400, Failure.serializer(), Failure("unknown action"))
                    return
                }
            }
            response.send(200, "{}".toByteArray(), "application/json")
        } catch (e: Exception) {
            val (status, failure) = explain(device, e)
            reply(response, status, Failure.serializer(), failure)
        }
    }

    fun close() {
        scheduler.shutdownNow()
    }

    companion object {
        /** Turns a failed command into a reply for the person holding the phone. */
        fun explain(device: Device, error: Throwable): Pair<Int, Failure> = when {
            error is NotFoundException -> 404 to Failure("This video is no longer in the library.", "Refresh the page.")
            error is NotAllowedException || error is SocketTimeoutException -> 502 to Failure(
                "${device.name} did not accept the video.",
                if (device.samsung) {
                    "If the TV asks whether to allow this device, choose Allow and press Play again. To stop it asking, set " +
                        "Settings → General → External Device Manager → Device Connection Manager → Access Notification to First time only."
                } else {
                    "Check the TV for a question about this device, then press Play again."
                },
            )
            error is UpnpException && error.code == UpnpCode.RESOURCE_NOT_FOUND -> 502 to Failure(
                "${device.name} could not open the video.",
                "Press Play again. If it keeps failing, open StreamBox in the TV's media app and play it from ▶ Play next.",
            )
            error is UpnpException && error.code == UpnpCode.ILLEGAL_MIME -> 502 to Failure(
                "${device.name} cannot play this kind of file.", "Play it in the browser instead, which converts it.",
            )
            error is ConnectException -> 502 to Failure("${device.name} did not answer.", "Check that the TV is on, then search for TVs again.")
            else -> 502 to Failure("${device.name} refused the video: ${error.message}")
        }

        /** The local address the routing table uses to reach [host]. */
        fun routeAddress(host: String): String = DatagramSocket().use { socket ->
            socket.connect(InetAddress.getByName(host), 1900)
            socket.localAddress.hostAddress ?: throw IOException("no local address towards $host")
        }
    }
}
