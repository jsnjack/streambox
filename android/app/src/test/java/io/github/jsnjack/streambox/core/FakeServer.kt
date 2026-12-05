package io.github.jsnjack.streambox.core

import java.io.Closeable
import java.net.InetAddress
import java.util.concurrent.Executors

/** A server on loopback for tests, built on the relay's own HTTP server. */
class FakeServer(handler: (ServerRequest, ServerResponse) -> Unit) : Closeable {
    private val executor = Executors.newCachedThreadPool { Thread(it).apply { isDaemon = true } }
    private val server = HttpServer(executor, handler)
    val port = server.start(0, InetAddress.getLoopbackAddress())
    val base = "http://127.0.0.1:$port"

    override fun close() {
        server.close()
        executor.shutdownNow()
    }
}

/** Waits up to [ms] for [condition]. */
fun eventually(ms: Long = 5_000, condition: () -> Boolean): Boolean {
    val deadline = System.currentTimeMillis() + ms
    while (System.currentTimeMillis() < deadline) {
        if (condition()) return true
        Thread.sleep(20)
    }
    return condition()
}
