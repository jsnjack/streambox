package io.github.jsnjack.streambox.core

import java.io.BufferedInputStream
import java.io.BufferedOutputStream
import java.io.ByteArrayOutputStream
import java.io.Closeable
import java.io.EOFException
import java.io.FilterInputStream
import java.io.IOException
import java.io.InputStream
import java.io.OutputStream
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.ServerSocket
import java.net.Socket
import java.net.SocketException
import java.net.SocketTimeoutException
import java.net.URI
import java.net.URLDecoder
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.ExecutorService
import java.util.concurrent.atomic.AtomicBoolean

// A small HTTP/1.1 server and client. The relay needs exact control over
// what it forwards (the TV's Host header, no transparent compression, no
// automatic redirects or retries of POSTs) and methods such as SUBSCRIBE
// and NOTIFY, which the platform's HttpURLConnection refuses.

private const val LINE_LIMIT = 16 * 1024
private const val HEADER_LIMIT = 100
private val CRLF = "\r\n".toByteArray()

/** HTTP headers, case-insensitive by name, in order. */
class Headers : Iterable<Pair<String, String>> {
    private val list = ArrayList<Pair<String, String>>()

    operator fun get(name: String): String? = list.firstOrNull { it.first.equals(name, ignoreCase = true) }?.second

    fun all(name: String): List<String> = list.filter { it.first.equals(name, ignoreCase = true) }.map { it.second }

    operator fun set(name: String, value: String) {
        remove(name)
        list += name to value
    }

    fun add(name: String, value: String) {
        list += name to value
    }

    fun remove(name: String) {
        list.removeAll { it.first.equals(name, ignoreCase = true) }
    }

    fun has(name: String) = get(name) != null

    override fun iterator() = list.toList().iterator()

    fun copy() = Headers().also { copy -> list.forEach { copy.add(it.first, it.second) } }
}

/** Headers that describe one connection, not the message, per RFC 9110. */
val hopByHop = setOf("connection", "keep-alive", "proxy-connection", "transfer-encoding", "te", "trailer", "upgrade", "proxy-authenticate", "proxy-authorization")

internal fun readLine(input: InputStream): String? {
    val line = ByteArrayOutputStream(128)
    while (true) {
        val b = input.read()
        if (b < 0) {
            if (line.size() == 0) return null
            throw EOFException("connection closed mid-line")
        }
        if (b == '\n'.code) break
        if (line.size() >= LINE_LIMIT) throw IOException("header line too long")
        line.write(b)
    }
    val bytes = line.toByteArray()
    val end = if (bytes.isNotEmpty() && bytes.last() == '\r'.code.toByte()) bytes.size - 1 else bytes.size
    return String(bytes, 0, end, Charsets.ISO_8859_1)
}

internal fun readHeaders(input: InputStream): Headers {
    val headers = Headers()
    repeat(HEADER_LIMIT) {
        val line = readLine(input) ?: throw EOFException("connection closed in headers")
        if (line.isEmpty()) return headers
        val colon = line.indexOf(':')
        if (colon > 0) headers.add(line.substring(0, colon).trim(), line.substring(colon + 1).trim())
    }
    throw IOException("too many headers")
}

/** Reads exactly [length] bytes, then reports the end. */
internal class FixedLengthInputStream(input: InputStream, private var remaining: Long) : FilterInputStream(input) {
    override fun read(): Int {
        if (remaining <= 0) return -1
        val b = super.read()
        if (b < 0) throw EOFException("body ended $remaining bytes early")
        remaining--
        return b
    }

    override fun read(b: ByteArray, off: Int, len: Int): Int {
        if (remaining <= 0) return -1
        val n = super.read(b, off, minOf(len.toLong(), remaining).toInt())
        if (n < 0) throw EOFException("body ended $remaining bytes early")
        remaining -= n
        return n
    }

    override fun available() = minOf(super.available().toLong(), remaining).toInt()

    val done get() = remaining <= 0

    override fun close() {}
}

/** Decodes a chunked body. */
internal class ChunkedInputStream(input: InputStream) : FilterInputStream(input) {
    private var chunk = 0L
    var done = false
        private set

    private fun next(): Boolean {
        if (done) return false
        if (chunk == 0L) {
            val size = readLine(`in`)?.substringBefore(';')?.trim() ?: throw EOFException("chunked body ended")
            chunk = size.toLongOrNull(16) ?: throw IOException("bad chunk size $size")
            if (chunk == 0L) {
                while (!readLine(`in`).isNullOrEmpty()) { /* trailers */ }
                done = true
                return false
            }
        }
        return true
    }

    override fun read(): Int {
        val one = ByteArray(1)
        return if (read(one, 0, 1) < 0) -1 else one[0].toInt() and 0xff
    }

    override fun read(b: ByteArray, off: Int, len: Int): Int {
        if (!next()) return -1
        val n = super.read(b, off, minOf(len.toLong(), chunk).toInt())
        if (n < 0) throw EOFException("chunk ended early")
        chunk -= n
        if (chunk == 0L) readLine(`in`)
        return n
    }

    override fun available() = if (done) 0 else minOf(super.available().toLong(), chunk).toInt()

    override fun close() {}
}

/** Encodes a chunked body; close writes the last chunk. */
internal class ChunkedOutputStream(private val out: OutputStream) : OutputStream() {
    override fun write(b: Int) = write(byteArrayOf(b.toByte()), 0, 1)

    override fun write(b: ByteArray, off: Int, len: Int) {
        if (len == 0) return
        out.write(Integer.toHexString(len).toByteArray())
        out.write(CRLF)
        out.write(b, off, len)
        out.write(CRLF)
    }

    override fun flush() = out.flush()

    override fun close() {
        out.write("0\r\n\r\n".toByteArray())
        out.flush()
    }
}

fun parseQuery(query: String): Map<String, String> =
    query.split('&').filter { it.isNotEmpty() }.associate {
        val (name, value) = if ('=' in it) it.substringBefore('=') to it.substringAfter('=') else it to ""
        URLDecoder.decode(name, "UTF-8") to URLDecoder.decode(value, "UTF-8")
    }

/** A request the server received. */
class ServerRequest(
    val method: String,
    val target: String,
    val version: String,
    val headers: Headers,
    val body: InputStream,
    val remote: InetAddress,
    val local: InetAddress,
    val localPort: Int,
) {
    val path: String get() = target.substringBefore('?')
    val query: Map<String, String> by lazy { parseQuery(target.substringAfter('?', "")) }

    /** Reads the whole body, refusing more than [limit] bytes. */
    fun readBody(limit: Int = 1 shl 20): ByteArray {
        val out = ByteArrayOutputStream()
        val buffer = ByteArray(16 * 1024)
        while (true) {
            val n = body.read(buffer)
            if (n < 0) return out.toByteArray()
            if (out.size() + n > limit) throw IOException("request body over $limit bytes")
            out.write(buffer, 0, n)
        }
    }
}

/** The reply to a [ServerRequest]. */
class ServerResponse internal constructor(
    private val raw: OutputStream,
    private val head: Boolean,
    private val http11: Boolean,
    var keepAlive: Boolean,
) {
    val headers = Headers()
    var committed = false
        private set
    private var body: OutputStream? = null

    /** Sends a whole reply. */
    fun send(status: Int, body: ByteArray = ByteArray(0), contentType: String? = null) {
        if (contentType != null) headers["Content-Type"] = contentType
        stream(status, body.size.toLong()).use { it.write(body) }
    }

    fun sendText(status: Int, text: String) = send(status, text.toByteArray(), "text/plain; charset=utf-8")

    /**
     * Starts a reply with a body of [length] bytes, or of unknown length
     * when it is negative, and returns the stream to write it to. Close the
     * stream to finish the reply.
     */
    fun stream(status: Int, length: Long): OutputStream {
        check(!committed) { "reply already started" }
        committed = true
        val bodyless = head || status == 204 || status == 304 || status / 100 == 1
        val chunked = length < 0 && !bodyless && http11
        if (length < 0 && !bodyless && !http11) keepAlive = false
        for (name in listOf("Content-Length", "Transfer-Encoding", "Connection")) headers.remove(name)
        when {
            length >= 0 && status != 204 && status != 304 -> headers["Content-Length"] = length.toString()
            chunked -> headers["Transfer-Encoding"] = "chunked"
        }
        if (!keepAlive) headers["Connection"] = "close"
        val head = StringBuilder("HTTP/1.1 ").append(status).append(' ').append(reason(status)).append("\r\n")
        for ((name, value) in headers) head.append(name).append(": ").append(value).append("\r\n")
        head.append("\r\n")
        raw.write(head.toString().toByteArray(Charsets.ISO_8859_1))
        val out: OutputStream = when {
            bodyless -> NullOutputStream
            chunked -> ChunkedOutputStream(raw)
            else -> raw
        }
        val wrapped = object : OutputStream() {
            override fun write(b: Int) = out.write(b)
            override fun write(b: ByteArray, off: Int, len: Int) = out.write(b, off, len)
            override fun flush() = raw.flush()
            override fun close() {
                if (out is ChunkedOutputStream) out.close() else raw.flush()
            }
        }
        body = wrapped
        return wrapped
    }

    internal fun finish() {
        if (!committed) sendText(500, "no reply")
        body?.close()
    }

    private object NullOutputStream : OutputStream() {
        override fun write(b: Int) {}
        override fun write(b: ByteArray, off: Int, len: Int) {}
    }
}

fun reason(status: Int) = when (status) {
    200 -> "OK"
    204 -> "No Content"
    206 -> "Partial Content"
    301 -> "Moved Permanently"
    302 -> "Found"
    303 -> "See Other"
    304 -> "Not Modified"
    400 -> "Bad Request"
    403 -> "Forbidden"
    404 -> "Not Found"
    405 -> "Method Not Allowed"
    410 -> "Gone"
    412 -> "Precondition Failed"
    413 -> "Content Too Large"
    416 -> "Range Not Satisfiable"
    429 -> "Too Many Requests"
    500 -> "Internal Server Error"
    502 -> "Bad Gateway"
    503 -> "Service Unavailable"
    else -> "Status"
}

/**
 * Serves HTTP/1.1 with keep-alive, one thread from [executor] per
 * connection.
 */
class HttpServer(
    private val executor: ExecutorService,
    private val handler: (ServerRequest, ServerResponse) -> Unit,
) : Closeable {
    private var socket: ServerSocket? = null
    private val connections = ConcurrentHashMap.newKeySet<Socket>()
    private val closed = AtomicBoolean(false)

    /** Listens on [port] (0 picks one) and returns the port. */
    fun start(port: Int, address: InetAddress? = null): Int {
        val server = ServerSocket()
        server.reuseAddress = true
        server.bind(InetSocketAddress(address, port), 64)
        socket = server
        val thread = Thread({ accept(server) }, "relay-http-accept")
        thread.isDaemon = true
        thread.start()
        return server.localPort
    }

    private fun accept(server: ServerSocket) {
        while (!closed.get()) {
            val connection = try {
                server.accept()
            } catch (e: IOException) {
                if (!closed.get()) Log.warn("relay: accept: ${e.message}")
                return
            }
            connections += connection
            try {
                executor.execute { serve(connection) }
            } catch (e: Exception) {
                connections -= connection
                runCatching { connection.close() }
            }
        }
    }

    private fun serve(connection: Socket) {
        try {
            connection.soTimeout = 120_000
            connection.tcpNoDelay = true
            val input = BufferedInputStream(connection.getInputStream(), 16 * 1024)
            val output = BufferedOutputStream(connection.getOutputStream(), 64 * 1024)
            while (!closed.get()) {
                val line = readLine(input) ?: return
                if (line.isEmpty()) continue
                val parts = line.split(' ')
                if (parts.size != 3) return
                val headers = readHeaders(input)
                val (method, target, version) = parts
                val http11 = version == "HTTP/1.1"
                val connectionHeader = headers["Connection"]?.lowercase().orEmpty()
                val keepAlive = if (http11) "close" !in connectionHeader else "keep-alive" in connectionHeader
                val length = headers["Content-Length"]?.toLongOrNull()
                val body: InputStream = when {
                    headers["Transfer-Encoding"]?.contains("chunked", ignoreCase = true) == true -> ChunkedInputStream(input)
                    length != null && length > 0 -> FixedLengthInputStream(input, length)
                    else -> FixedLengthInputStream(input, 0)
                }
                val request = ServerRequest(method, target, version, headers, body, connection.inetAddress, connection.localAddress, connection.localPort)
                val response = ServerResponse(output, method == "HEAD", http11, keepAlive)
                try {
                    handler(request, response)
                } catch (e: IOException) {
                    throw e
                } catch (e: Exception) {
                    Log.warn("relay: ${request.method} ${request.path}: $e")
                    if (!response.committed) {
                        response.keepAlive = false
                        response.sendText(500, "The relay failed: ${e.message}")
                    }
                    return
                }
                response.finish()
                output.flush()
                if (!response.keepAlive || !drained(body)) return
            }
        } catch (_: SocketTimeoutException) {
        } catch (_: SocketException) {
        } catch (_: EOFException) {
        } catch (e: IOException) {
            Log.debug("relay: connection: ${e.message}")
        } finally {
            connections -= connection
            runCatching { connection.close() }
        }
    }

    /** Skips what the handler left of the request body, if it is small. */
    private fun drained(body: InputStream): Boolean {
        val buffer = ByteArray(8192)
        var skipped = 0
        while (skipped < 1 shl 20) {
            val n = body.read(buffer)
            if (n < 0) return true
            skipped += n
        }
        return false
    }

    override fun close() {
        if (!closed.compareAndSet(false, true)) return
        runCatching { socket?.close() }
        for (connection in connections) runCatching { connection.close() }
    }
}

/** A reply from [HttpClient]. Close it to free the connection. */
class ClientResponse internal constructor(
    val status: Int,
    val reason: String,
    val headers: Headers,
    val body: InputStream,
    private val release: (Boolean) -> Unit,
) : Closeable {
    private var released = false

    fun text(limit: Int = 1 shl 20): String = String(readBytes(limit), Charsets.UTF_8)

    fun readBytes(limit: Int = 1 shl 20): ByteArray {
        val out = ByteArrayOutputStream()
        val buffer = ByteArray(16 * 1024)
        while (true) {
            val n = body.read(buffer)
            if (n < 0) break
            if (out.size() + n > limit) throw IOException("reply over $limit bytes")
            out.write(buffer, 0, n)
        }
        return out.toByteArray()
    }

    override fun close() {
        if (released) return
        released = true
        val complete = when (body) {
            is FixedLengthInputStream -> body.done
            is ChunkedInputStream -> body.done
            else -> false
        }
        release(complete)
    }
}

/**
 * Sends HTTP/1.1 requests, keeping idle connections per host for reuse.
 * A request whose reused connection turns out to be closed is sent again
 * once on a new connection.
 */
class HttpClient(
    private val connectTimeout: Int = 10_000,
    private val readTimeout: Int = 30_000,
    /** Binds sockets to a network before they connect, such as the Wi-Fi. */
    private val bind: (Socket) -> Unit = {},
) {
    private val idle = ConcurrentHashMap<String, ArrayDeque<Pair<Socket, Long>>>()

    fun execute(
        method: String,
        url: String,
        headers: Headers = Headers(),
        body: ByteArray? = null,
        readTimeout: Int = this.readTimeout,
    ): ClientResponse {
        val uri = URI(url)
        require(uri.scheme == "http") { "only http is supported: $url" }
        val host = uri.host ?: throw IOException("no host in $url")
        val port = if (uri.port > 0) uri.port else 80
        val target = (uri.rawPath?.ifEmpty { "/" } ?: "/") + (uri.rawQuery?.let { "?$it" } ?: "")
        val key = "$host:$port"
        val hostHeader = if (port == 80) host else "$host:$port"
        val message = StringBuilder().append(method).append(' ').append(target).append(" HTTP/1.1\r\n")
        if (!headers.has("Host")) message.append("Host: ").append(hostHeader).append("\r\n")
        for ((name, value) in headers) {
            if (name.lowercase() in hopByHop || name.equals("Content-Length", true)) continue
            message.append(name).append(": ").append(value).append("\r\n")
        }
        if (body != null || method == "POST" || method == "PUT") message.append("Content-Length: ").append(body?.size ?: 0).append("\r\n")
        message.append("\r\n")
        val head = message.toString().toByteArray(Charsets.ISO_8859_1)

        var attempt = 0
        while (true) {
            val (socket, reused) = take(key) ?: (connect(host, port) to false)
            try {
                socket.soTimeout = readTimeout
                val output = socket.getOutputStream()
                output.write(head)
                if (body != null) output.write(body)
                output.flush()
                val input = BufferedInputStream(socket.getInputStream(), 64 * 1024)
                val statusLine = readLine(input) ?: throw EOFException("connection closed before the reply")
                val parts = statusLine.split(' ', limit = 3)
                val status = parts.getOrNull(1)?.toIntOrNull() ?: throw IOException("bad status line: $statusLine")
                val replyHeaders = readHeaders(input)
                val length = replyHeaders["Content-Length"]?.toLongOrNull()
                val closeAfter = replyHeaders["Connection"]?.contains("close", true) == true
                val replyBody: InputStream = when {
                    method == "HEAD" || status == 204 || status == 304 || status / 100 == 1 -> FixedLengthInputStream(input, 0)
                    replyHeaders["Transfer-Encoding"]?.contains("chunked", true) == true -> ChunkedInputStream(input)
                    length != null -> FixedLengthInputStream(input, length)
                    else -> input
                }
                return ClientResponse(status, parts.getOrNull(2).orEmpty(), replyHeaders, replyBody) { complete ->
                    if (complete && !closeAfter && replyBody !== input) give(key, socket) else runCatching { socket.close() }
                }
            } catch (e: IOException) {
                runCatching { socket.close() }
                // A kept connection the server closed meanwhile: try a new one.
                if (reused && attempt == 0) {
                    attempt++
                    continue
                }
                throw e
            }
        }
    }

    private fun connect(host: String, port: Int): Socket {
        val socket = Socket()
        bind(socket)
        socket.tcpNoDelay = true
        socket.connect(InetSocketAddress(host, port), connectTimeout)
        return socket
    }

    private fun take(key: String): Pair<Socket, Boolean>? {
        val queue = idle[key] ?: return null
        synchronized(queue) {
            val now = System.nanoTime()
            while (queue.isNotEmpty()) {
                val (socket, since) = queue.removeLast()
                if (now - since < 50_000_000_000L && !socket.isClosed) return socket to true
                runCatching { socket.close() }
            }
        }
        return null
    }

    private fun give(key: String, socket: Socket) {
        val queue = idle.getOrPut(key) { ArrayDeque() }
        synchronized(queue) {
            if (queue.size >= 8) {
                runCatching { socket.close() }
                return
            }
            queue.addLast(socket to System.nanoTime())
        }
    }

    /** Closes the idle connections. */
    fun close() {
        for (queue in idle.values) synchronized(queue) {
            queue.forEach { runCatching { it.first.close() } }
            queue.clear()
        }
    }
}
