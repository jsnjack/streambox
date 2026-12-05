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
//   POST /ui/tv/play     {"tv":id,"id":video,"next":bool} loads and plays a video
//   POST /ui/tv/control  {"tv":id,"action":"pause|resume|stop|seek|volume|next","value":n}
//   GET  /ui/tv/status   what each TV playing a video from here is doing

private const val START_GRACE_MS = 20_000L
private const val END_MARGIN = 30.0
private const val STOPPED_LINGER_MS = 10_000L
private const val UNREACHABLE_MS = 30_000L
private const val VOLUME_EVERY = 5

/** The library side of Play on TV: the server, through the relay. */
interface TvLibrary {
    /** Describes a video with its links under [base]; throws [NotFoundException]. */
    fun media(id: String, base: String): Media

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
)

@Serializable
private data class SessionList(val sessions: List<SessionView>)

@Serializable
private data class PlayRequest(val tv: String = "", val id: String = "", val next: Boolean = false)

@Serializable
private data class ControlRequest(val tv: String = "", val action: String = "", val value: Double = 0.0)

@Serializable
data class Failure(val error: String, val hint: String? = null)

@Serializable
private data class PlayAnswer(val title: String)

class TvApi(
    val finder: Finder,
    private val control: Controller,
    private val library: TvLibrary,
    private val port: () -> Int,
    /** Runs before a video goes to a TV, so its first bytes are ready. */
    private val prepare: (String) -> Unit = {},
    private val localAddress: (String) -> String = ::routeAddress,
    private val pollMs: Long = 1000,
) {
    private class Session(
        val device: Device,
        @Volatile var id: String,
        @Volatile var title: String,
        @Volatile var next: Boolean,
    ) {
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

    /** Plays a video on a TV and follows it, as the web UI's Play on TV does; returns its title. */
    fun play(device: Device, id: String, next: Boolean): String {
        val title = send(device, id)
        startSession(device, id, title, next)
        return title
    }

    private fun play(request: ServerRequest, response: ServerResponse) {
        if (!method(request, response, "POST")) return
        val body = runCatching { json.decodeFromString(PlayRequest.serializer(), String(request.readBody(4096))) }.getOrNull()
        if (body == null) {
            reply(response, 400, Failure.serializer(), Failure("invalid request"))
            return
        }
        val device = finder.get(body.tv)
        if (device == null) {
            reply(response, 404, Failure.serializer(), Failure("That TV is no longer on the network.", "Search for TVs again."))
            return
        }
        try {
            val title = play(device, body.id, body.next)
            reply(response, 200, PlayAnswer.serializer(), PlayAnswer(title))
        } catch (e: Exception) {
            Log.warn("relay: play on ${device.name}: ${e.message}")
            val (status, failure) = explain(device, e)
            reply(response, status, Failure.serializer(), failure)
        }
    }

    /** Sends one video to a TV and returns its title. */
    fun send(device: Device, id: String): String {
        val host = device.host.ifEmpty { throw IOException("the TV has no address") }
        val base = "http://${localAddress(host)}:${port()}"
        val media = library.media(id, base)
        prepare(id)
        control.play(device, media)
        Log.info("relay: playing ${media.title} on ${device.name}")
        return media.title
    }

    private fun startSession(device: Device, id: String, title: String, next: Boolean) {
        val session = Session(device, id, title, next)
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

    private fun playNext(session: Session): Boolean {
        val nextId = runCatching { library.next(session.id) }.getOrNull().orEmpty()
        if (nextId.isEmpty()) return false
        return try {
            val title = send(session.device, nextId)
            session.id = nextId
            session.title = title
            session.started = System.currentTimeMillis()
            session.status = TvStatus("TRANSITIONING")
            session.stopped = 0
            true
        } catch (e: Exception) {
            Log.warn("relay: next episode on ${session.device.name}: ${e.message}")
            false
        }
    }

    fun sessions(): List<SessionView> = synchronized(sessions) {
        sessions.values.map {
            SessionView(it.device.id, it.device.name, it.device.samsung, it.id, it.title, it.status.state,
                it.status.position, it.status.duration, it.volume, it.next, it.message)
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
