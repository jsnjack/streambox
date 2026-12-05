package io.github.jsnjack.streambox.core

import org.junit.Assert.assertEquals
import org.junit.Test

class HttpTest {
    @Test
    fun keepsHostAndCustomMethods() {
        FakeServer { request, response ->
            response.sendText(200, "${request.method} ${request.target} ${request.headers["Host"]} ${String(request.readBody())}")
        }.use { server ->
            val client = HttpClient()
            val headers = Headers().apply { this["CALLBACK"] = "<http://x/>" }
            client.execute("SUBSCRIBE", "${server.base}/events?a=1", headers, "body".toByteArray()).use {
                assertEquals(200, it.status)
                assertEquals("SUBSCRIBE /events?a=1 127.0.0.1:${server.port} body", it.text())
            }
            // The connection is reused for the next request.
            client.execute("GET", "${server.base}/again").use { assertEquals("GET /again 127.0.0.1:${server.port} ", it.text()) }
            client.close()
        }
    }

    @Test
    fun streamsChunkedReplies() {
        val part = ByteArray(100_000) { (it % 251).toByte() }
        FakeServer { _, response ->
            val out = response.stream(200, -1)
            repeat(3) { out.write(part); out.flush() }
            out.close()
        }.use { server ->
            val client = HttpClient()
            client.execute("GET", server.base + "/").use {
                assertEquals("chunked", it.headers["Transfer-Encoding"]?.lowercase())
                val body = it.readBytes(1 shl 20)
                assertEquals(300_000, body.size)
                assertEquals(part.toList(), body.copyOfRange(200_000, 300_000).toList())
            }
            client.close()
        }
    }
}
