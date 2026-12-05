package io.github.jsnjack.streambox.core

import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import java.io.IOException
import java.net.URI
import java.net.URLEncoder
import kotlin.math.max

/** Where the core's messages go: logcat in the app, stdout in tests. */
object Log {
    enum class Level { DEBUG, INFO, WARN }

    @Volatile
    var sink: (Level, String) -> Unit = { level, message -> if (level >= Level.INFO) println(message) }

    fun debug(message: String) = sink(Level.DEBUG, message)
    fun info(message: String) = sink(Level.INFO, message)
    fun warn(message: String) = sink(Level.WARN, message)
}

val json = Json {
    ignoreUnknownKeys = true
    encodeDefaults = true
    explicitNulls = false
}

const val TOKEN_HEADER = "X-StreamBox-Relay"
const val NAME_HEADER = "X-StreamBox-Relay-Name"
const val PREFETCH_HEADER = "X-StreamBox-Prefetch"
const val LINK_SPEED_HEADER = "X-StreamBox-Link-Speed"

/** What pairing with a server gives the relay. */
@Serializable
data class Pairing(
    val server: String,
    val id: String,
    val token: String,
    /** The server's name, for messages. */
    val name: String = "",
)

/** The server refuses this relay: it must be paired again. */
class NotPairedException : IOException("The server does not accept this relay any more. Pair it again from the server's Away page.")

/** The server has no such video. */
class NotFoundException(what: String) : IOException("$what not found")

/** The server's identity as the relay announces it. */
@Serializable
data class ServerState(val name: String = "", val uuid: String = "", val updateID: Long = 0)

@Serializable
data class HelloTv(val address: String, val name: String, val playing: String? = null)

@Serializable
data class Hello(
    val version: String,
    val network: String,
    val address: String,
    val speed: Double,
    val latency: Double,
    val cached: Long,
    val ready: Int,
    val tvs: List<HelloTv>,
)

@Serializable
data class PlayedEvent(val client: String, val id: String, val offset: Long, val length: Long)

@Serializable
data class PlayedReport(val events: List<PlayedEvent>)

@Serializable
data class PlayedAnswer(val finished: List<String> = emptyList())

/** A video for Play on TV, with links under the relay's address. */
@Serializable
data class RemoteMedia(
    val url: String = "",
    val title: String = "",
    val mime: String = "",
    val metadata: String = "",
    val next: String = "",
)

/** A video in the server's /ui/library.json. */
@Serializable
data class LibraryVideo(
    val id: String,
    val title: String,
    val folder: String = "",
    val episode: String = "",
    val size: Long = 0,
    val mime: String = "",
    val watched: Boolean = false,
    val thumbnail: String = "",
)

@Serializable
data class LibraryList(val name: String = "", val videos: List<LibraryVideo> = emptyList())

@Serializable
private data class PairRequest(val code: String, val name: String)

@Serializable
private data class PairAnswer(val id: String = "", val token: String = "", val name: String = "")

/**
 * The server address and code in a pairing link: the Away page's
 * http://host:port/relay/pair?code=…, or streambox://pair?server=…&code=…
 * from its "Open in the app" button.
 */
data class PairLink(val server: String, val code: String) {
    companion object {
        fun parse(link: String, server: String = ""): PairLink {
            val text = link.trim()
            if ("://" in text) {
                val uri = runCatching { URI(text) }.getOrNull() ?: throw IllegalArgumentException("That is not a pairing link.")
                val query = parseQuery(uri.rawQuery.orEmpty())
                val code = query["code"].orEmpty()
                require(code.isNotBlank()) { "The link has no pairing code." }
                val base = if (uri.scheme == "streambox") query["server"].orEmpty() else "${uri.scheme}://${uri.rawAuthority}"
                return PairLink(normalizeServer(base.ifBlank { server }), code)
            }
            require(server.isNotBlank()) { "Enter the server's address too, such as 10.8.0.1:8080." }
            return PairLink(normalizeServer(server), text)
        }

        fun normalizeServer(server: String): String {
            val text = server.trim().trimEnd('/')
            require(text.isNotEmpty()) { "Enter the server's address, such as 10.8.0.1:8080." }
            val withScheme = if ("://" in text) text else "http://$text"
            val uri = runCatching { URI(withScheme) }.getOrNull()
            require(uri != null && uri.scheme == "http" && !uri.host.isNullOrEmpty()) { "\"$server\" is not an address such as 10.8.0.1:8080." }
            return "http://${uri.rawAuthority}"
        }
    }
}

/** Requests to the home server as a paired relay. */
class Upstream(
    val pairing: Pairing,
    private val relayName: String,
    val client: HttpClient = HttpClient(),
) {
    val server = pairing.server.trimEnd('/')

    /** Download speed from the server in bits per second; 0 until measured. */
    @Volatile
    var speed = 0.0

    /** Last measured round trip in milliseconds. */
    @Volatile
    var latency = 0.0

    /** When requests started failing; 0 while they work. */
    @Volatile
    var downSince = 0L
        private set

    fun sign(headers: Headers) {
        headers[TOKEN_HEADER] = "${pairing.id}:${pairing.token}"
        headers[NAME_HEADER] = relayName
        if (speed > 0) headers[LINK_SPEED_HEADER] = speed.toLong().toString() else headers.remove(LINK_SPEED_HEADER)
    }

    fun noteResult(ok: Boolean) {
        if (ok) downSince = 0 else if (downSince == 0L) downSince = System.currentTimeMillis()
    }

    /** Sends a request to the server; 403 becomes [NotPairedException]. */
    fun request(method: String, path: String, headers: Headers = Headers(), body: ByteArray? = null, readTimeout: Int = 15_000): ClientResponse {
        sign(headers)
        val response = try {
            client.execute(method, server + path, headers, body, readTimeout)
        } catch (e: IOException) {
            noteResult(false)
            throw e
        }
        noteResult(true)
        if (response.status == 403) {
            response.close()
            throw NotPairedException()
        }
        return response
    }

    private inline fun <reified T> call(method: String, path: String, body: Any? = null, encode: () -> String = { "" }): T {
        val headers = Headers()
        val bytes = if (body != null) encode().toByteArray().also { headers["Content-Type"] = "application/json" } else null
        request(method, path, headers, bytes).use { response ->
            if (response.status == 404) throw NotFoundException(path)
            val text = response.text()
            if (response.status / 100 != 2) throw IOException("$method $path: ${response.status} ${text.take(200)}")
            return json.decodeFromString(text.ifBlank { "{}" })
        }
    }

    fun state(): ServerState {
        val started = System.nanoTime()
        val state: ServerState = call("GET", "/relay/state")
        latency = (System.nanoTime() - started) / 1e6
        return state
    }

    fun hello(hello: Hello): ServerState = call("POST", "/relay/hello", hello) { json.encodeToString(Hello.serializer(), hello) }

    fun played(events: List<PlayedEvent>): PlayedAnswer =
        call("POST", "/relay/played", events) { json.encodeToString(PlayedReport.serializer(), PlayedReport(events)) }

    fun media(id: String, base: String): RemoteMedia = call("GET", "/relay/media?id=${encode(id)}&base=${encode(base)}")

    fun library(): LibraryList = call("GET", "/ui/library.json")

    fun playNext(id: String) {
        request("POST", "/relay/play-next?id=${encode(id)}", body = ByteArray(0)).use { it.readBytes() }
    }

    /**
     * Measures the download speed with up to two requests: a small one,
     * then one sized to take about two seconds.
     */
    fun probe(): Double {
        var size = 1L shl 20
        var measured = 0.0
        for (round in 0 until 2) {
            measured = download(size)
            val next = (measured / 8 * 2).toLong()
            if (next <= size * 2) break
            size = minOf(next, 32L shl 20)
        }
        speed = measured
        return measured
    }

    private fun download(size: Long): Double {
        request("GET", "/relay/speedtest?bytes=$size", readTimeout = 30_000).use { response ->
            if (response.status != 200) throw IOException("speed test: ${response.status}")
            val buffer = ByteArray(64 * 1024)
            // Time from the first byte, so the round trip does not count.
            if (response.body.read() < 0) throw IOException("speed test sent nothing")
            val started = System.nanoTime()
            var total = 0L
            while (true) {
                val n = response.body.read(buffer)
                if (n < 0) break
                total += n
            }
            val seconds = max((System.nanoTime() - started) / 1e9, 0.001)
            return total * 8 / seconds
        }
    }

    companion object {
        fun encode(text: String): String = URLEncoder.encode(text, "UTF-8")

        /** Exchanges a code from the server's Away page for a token. */
        fun pair(link: PairLink, relayName: String, client: HttpClient = HttpClient()): Pairing {
            val body = json.encodeToString(PairRequest.serializer(), PairRequest(link.code, relayName)).toByteArray()
            val headers = Headers().apply { this["Content-Type"] = "application/json" }
            val response = try {
                client.execute("POST", link.server + "/relay/pair", headers, body)
            } catch (e: IOException) {
                throw IOException("Cannot reach ${link.server}: ${e.message}. Is the VPN connected?", e)
            }
            response.use {
                val text = it.text(64 * 1024)
                if (it.status != 200) throw IOException(text.trim().ifEmpty { "The server answered ${it.status}." })
                val answer = json.decodeFromString(PairAnswer.serializer(), text)
                if (answer.id.isEmpty() || answer.token.isEmpty()) throw IOException("The server's answer is not a pairing.")
                return Pairing(link.server, answer.id, answer.token, answer.name)
            }
        }
    }
}
