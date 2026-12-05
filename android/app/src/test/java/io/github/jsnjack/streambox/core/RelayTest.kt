package io.github.jsnjack.streambox.core

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder
import java.net.Inet4Address
import java.net.InetAddress
import java.net.NetworkInterface
import java.util.concurrent.CopyOnWriteArrayList

class RelayTest {
    @get:Rule
    val folder = TemporaryFolder()

    private val video = ByteArray(3 shl 20) { (it * 7 % 253).toByte() }

    /** The home server: state, a device description that echoes what the relay sent, and one video. */
    private fun home() = FakeServer { request, response ->
        when (request.path) {
            "/relay/state" -> response.send(200, """{"name":"StreamBox (via Tablet)","uuid":"uuid-1","updateID":5}""".toByteArray(), "application/json")
            "/device.xml" -> response.sendText(
                200,
                "host=${request.headers["Host"]} token=${request.headers[TOKEN_HEADER]} for=${request.headers["X-Forwarded-For"]} " +
                    "prefetch=${request.headers[PREFETCH_HEADER]}",
            )
            "/files/42" -> {
                response.headers["Content-Type"] = "video/mp4"
                val range = Relay.parseRange(request.headers["Range"], video.size.toLong())
                val (from, to) = range ?: (0L to video.size - 1L)
                if (range != null) response.headers["Content-Range"] = "bytes $from-$to/${video.size}"
                val out = response.stream(if (range != null) 206 else 200, to - from + 1)
                if (request.method == "GET") out.write(video, from.toInt(), (to - from + 1).toInt())
                out.close()
            }
            else -> response.sendText(404, "not found")
        }
    }

    private fun relay(home: FakeServer): Relay {
        val loopback = InetAddress.getLoopbackAddress() as Inet4Address
        val config = RelayConfig(
            pairing = Pairing(home.base, "relay", "token", "Home"),
            name = "Tablet",
            version = "test",
            network = SharedNetwork(NetworkInterface.getByInetAddress(loopback), loopback, 8),
            port = 0,
            cacheDir = folder.newFolder("cache"),
            announce = false,
        )
        return Relay(config).also { it.start() }
    }

    @Test
    fun forwardsKeepingTheHostAndSigning() {
        home().use { home ->
            val relay = relay(home)
            val client = HttpClient()
            val base = "http://127.0.0.1:${relay.port}"
            client.execute("GET", "$base/device.xml").use {
                assertEquals("host=127.0.0.1:${relay.port} token=relay:token for=127.0.0.1 prefetch=null", it.text())
            }
            client.execute("POST", "$base/ui/restart", body = ByteArray(0)).use { assertEquals(403, it.status) }
            client.execute("GET", "$base/relay/state").use { assertEquals(403, it.status) }
            val range = Headers().apply { this["Range"] = "bytes=1000000-1999999" }
            client.execute("GET", "$base/files/42", range).use {
                assertEquals(206, it.status)
                assertEquals("bytes 1000000-1999999/${video.size}", it.headers["Content-Range"])
                assertArrayEquals(video.copyOfRange(1_000_000, 2_000_000), it.readBytes(4 shl 20))
            }
            assertTrue(eventually { relay.status.value.serverReachable && relay.status.value.announcedName == "StreamBox (via Tablet)" })
            client.close()
            relay.stop()
        }
    }

    @Test
    fun answersEventSubscriptionsItself() {
        val notifications = CopyOnWriteArrayList<String>()
        home().use { home ->
            FakeServer { request, response ->
                notifications += String(request.readBody())
                response.send(200)
            }.use { tv ->
                val relay = relay(home)
                assertTrue(eventually { relay.status.value.serverReachable })
                val client = HttpClient()
                val subscribe = Headers().apply { this["CALLBACK"] = "<${tv.base}/>"; this["NT"] = "upnp:event" }
                client.execute("SUBSCRIBE", "http://127.0.0.1:${relay.port}/contentdirectory/events", subscribe).use { assertEquals(200, it.status) }
                assertTrue(eventually { notifications.any { "<SystemUpdateID>5</SystemUpdateID>" in it } })
                client.close()
                relay.stop()
            }
        }
    }
}
