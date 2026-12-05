package io.github.jsnjack.streambox.core

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Assume.assumeTrue
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder
import java.io.DataInputStream
import java.io.File
import java.net.Inet4Address
import java.net.InetAddress
import java.net.NetworkInterface

/**
 * The Kotlin relay against a real `streambox` server. Runs only when told
 * where one is, with relays on and a fresh pairing code from its Away page:
 *
 *   STREAMBOX_E2E_SERVER=http://10.0.0.5:8080 STREAMBOX_E2E_CODE=ABCD-EFGH \
 *   STREAMBOX_E2E_FILE=/path/to/the/only/video ./gradlew :app:testDebugUnitTest --tests '*InteropTest'
 */
class InteropTest {
    @get:Rule
    val folder = TemporaryFolder()

    @Test
    fun relaysARealServer() {
        val server = System.getenv("STREAMBOX_E2E_SERVER").orEmpty()
        val code = System.getenv("STREAMBOX_E2E_CODE").orEmpty()
        val file = File(System.getenv("STREAMBOX_E2E_FILE").orEmpty())
        assumeTrue("set STREAMBOX_E2E_SERVER, STREAMBOX_E2E_CODE and STREAMBOX_E2E_FILE", server.isNotEmpty() && code.isNotEmpty() && file.isFile)

        val client = HttpClient()
        val pairing = Upstream.pair(PairLink.parse(code, server), "Kotlin relay", client)
        val loopback = InetAddress.getLoopbackAddress() as Inet4Address
        val relay = Relay(
            RelayConfig(
                pairing, "Kotlin relay", "interop", SharedNetwork(NetworkInterface.getByInetAddress(loopback), loopback, 8),
                port = 18190, cacheDir = folder.newFolder("cache"), announce = false,
            ),
        )
        relay.start()
        try {
            val base = "http://127.0.0.1:${relay.port}"
            assertTrue(eventually { relay.status.value.serverReachable })
            val device = client.execute("GET", "$base/device.xml").use { it.text() }
            assertTrue(device, device.contains("(via Kotlin relay)</friendlyName>"))

            // Browse links point back at the relay, from the Host header.
            val browse = """<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
                <u:Browse xmlns:u="urn:schemas-upnp-org:service:ContentDirectory:1"><ObjectID>1</ObjectID><BrowseFlag>BrowseDirectChildren</BrowseFlag>
                <Filter>*</Filter><StartingIndex>0</StartingIndex><RequestedCount>0</RequestedCount><SortCriteria></SortCriteria></u:Browse></s:Body></s:Envelope>"""
            val soap = Headers().apply {
                this["Content-Type"] = "text/xml; charset=\"utf-8\""
                this["SOAPACTION"] = "\"urn:schemas-upnp-org:service:ContentDirectory:1#Browse\""
            }
            val didl = client.execute("POST", "$base/contentdirectory/control", soap, browse.toByteArray()).use { it.text() }
            val result = Xml.decode(Xml.parse(didl).find("Result")!!.text)
            val url = Regex(">($base/files/[0-9]+)<").find(result)?.groupValues?.get(1)
            assertTrue(result, url != null)

            // The whole video through the read-ahead cache.
            val bytes = client.execute("GET", url!!, readTimeout = 60_000).use { it.readBytes(Int.MAX_VALUE) }
            assertArrayEquals(file.readBytes(), bytes)

            val upstream = Upstream(pairing, "Kotlin relay", client)
            assertEquals(1, upstream.library().videos.size)
            val id = url.substringAfterLast('/')
            assertTrue(upstream.media(id, "http://192.168.0.23:8080").metadata.contains("http://192.168.0.23:8080/files/$id"))

            client.execute("POST", "$base/ui/delete?id=$id", body = ByteArray(0)).use { assertEquals(403, it.status) }

            // A converted stream passes through as FFmpeg makes it, with the
            // DLNA time seek both ways.
            val seek = Headers().apply { this["TimeSeekRange.dlna.org"] = "npt=10-" }
            client.execute("GET", "$base/convert/480p/$id", seek, readTimeout = 60_000).use {
                assertEquals(200, it.status)
                assertEquals("video/mpeg", it.headers["Content-Type"])
                val range = it.headers["TimeSeekRange.dlna.org"].orEmpty()
                assertTrue(range, range.startsWith("npt=10.000-"))
                val packets = ByteArray(188 * 100)
                DataInputStream(it.body).readFully(packets)
                for (i in packets.indices step 188) assertEquals("MPEG-TS sync byte at $i", 0x47.toByte(), packets[i])
            }

            // The relay reports in: the Away page shows the network it shares.
            assertTrue(eventually(10_000) {
                client.execute("GET", "$server/ui/away").use { it.text() }.contains("127.0.0.0/8")
            })
        } finally {
            relay.stop()
        }
        // Stopping sends what the TV read (the server then logs it as
        // watched, once per file and client within its window): nothing
        // stays queued, as it would after a failed report.
        assertEquals(emptyList<PlayedEvent>(), relay.cache!!.takePlayed())
        client.close()
    }
}
