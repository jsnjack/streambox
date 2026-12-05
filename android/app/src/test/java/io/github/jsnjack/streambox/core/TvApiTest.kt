package io.github.jsnjack.streambox.core

import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.Collections
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicLong

class TvApiTest {
    private fun ok(action: String) = """<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
        <u:${action}Response xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"></u:${action}Response></s:Body></s:Envelope>"""

    /** A TV that accepts everything, recording each action and the video it was given. */
    private fun tv(calls: MutableList<String>) = FakeServer { request, response ->
        val action = request.headers["SOAPACTION"].orEmpty().trim('"').substringAfter('#')
        val uri = Xml.parse(String(request.readBody())).find("CurrentURI")?.text.orEmpty()
        calls += if (uri.isEmpty()) action else "$action $uri"
        response.send(200, ok(action).toByteArray(), "text/xml")
    }

    private val library = object : TvLibrary {
        override fun media(id: String, base: String, quality: String) = if (quality == QUALITY_LOWER) {
            Media("$base/convert/720p/$id", "Episode $id", "video/mpeg", "", "Playing at 720p.", 2820.0)
        } else {
            Media("$base/files/$id", "Episode $id", "video/x-matroska", "", "", 2820.0)
        }

        override fun next(id: String) = ""
    }

    /** On a slow link Play on TV buffers the original; the TV starts once the wait is over, or at once when asked. */
    @Test
    fun buffersBeforePlaying() {
        val calls = Collections.synchronizedList(mutableListOf<String>())
        val wait = AtomicLong(600_000)
        val executor = Executors.newSingleThreadExecutor()
        tv(calls).use { server ->
            val device = Device("uuid:tv", "[TV] LG", "LG Electronics", "OLED", "${server.base}/avt", "${server.base}/rc")
            val api = TvApi(
                Finder(HttpClient(), executor, { null }, { emptySet() }), Controller(HttpClient(), retryWaitMs = 1), library, { 8080 },
                localAddress = { "192.168.0.23" }, pollMs = 10,
                hold = { _, media ->
                    assertEquals(2820.0, media.duration, 0.0)
                    wait.get()
                },
            )
            try {
                val played = api.play(device, "1", next = false)
                assertEquals(600_000L, played.startsInMs)
                assertEquals(emptyList<String>(), calls.toList())
                val waiting = api.sessions().single()
                assertEquals("BUFFERING", waiting.state)
                assertTrue(waiting.toString(), (waiting.startsIn ?: 0.0) > 590)

                // The download goes faster than expected: the wait ends.
                wait.set(0)
                assertTrue(eventually { calls.contains("SetAVTransportURI http://192.168.0.23:8080/files/1") })
                assertTrue(eventually { api.sessions().single().state != "BUFFERING" })

                // Lower quality now, from the web UI, ends a wait with a converted stream.
                wait.set(600_000)
                api.play(device, "2", next = false)
                FakeServer(api::handle).use { web ->
                    val reply = HttpClient().execute(
                        "POST", "${web.base}/ui/tv/control", body = """{"tv":"uuid:tv","action":"lower"}""".toByteArray(),
                    ).use { it.status to it.text() }
                    assertEquals(200, reply.first)
                    assertTrue(reply.second, reply.second.contains("Playing at 720p."))
                    assertTrue(calls.contains("SetAVTransportURI http://192.168.0.23:8080/convert/720p/2"))

                    // Stop while waiting ends the wait and leaves the TV alone.
                    api.play(device, "1", next = false)
                    val before = calls.size
                    val stopped = HttpClient().execute(
                        "POST", "${web.base}/ui/tv/control", body = """{"tv":"uuid:tv","action":"stop"}""".toByteArray(),
                    ).use { it.status }
                    assertEquals(200, stopped)
                    assertEquals(emptyList<SessionView>(), api.sessions())
                    assertEquals(before, calls.size)
                }
            } finally {
                api.close()
                executor.shutdownNow()
            }
        }
    }
}
