package io.github.jsnjack.streambox.core

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Test

class ProtocolTest {
    @Test
    fun parsesPairingLinksAndCodes() {
        assertEquals(PairLink("http://192.168.1.10:8080", "ABCD-EFGH"), PairLink.parse(" ABCD-EFGH ", "192.168.1.10:8080/"))
        assertEquals(PairLink("http://nuc:8080", "ABCD-EFGH"), PairLink.parse("http://nuc:8080/relay/pair?code=ABCD-EFGH"))
        // The pairing page's "Open in the StreamBox app" button.
        assertEquals(
            PairLink("http://192.168.1.10:8080", "ABCD-EFGH"),
            PairLink.parse("streambox://pair?server=http%3A%2F%2F192.168.1.10%3A8080&code=ABCD-EFGH"),
        )
        // At home the code stays empty.
        assertEquals(PairLink("http://192.168.1.10:8080", ""), PairLink.parse("", "192.168.1.10:8080"))
        assertThrows(IllegalArgumentException::class.java) { PairLink.parse("ABCD-EFGH") }
        assertThrows(IllegalArgumentException::class.java) { PairLink.parse("http://nuc:8080/relay/pair") }
        assertThrows(IllegalArgumentException::class.java) { PairLink.normalizeServer("ftp://nuc") }
    }

    /** At home the app pairs without a code, saying it is the app, not a web page. */
    @Test
    fun pairsWithoutACodeAtHome() {
        FakeServer { request, response ->
            val body = request.body.readBytes().decodeToString()
            if (request.path == "/relay/pair" && request.headers[PAIR_HEADER] == "1" && "\"code\":\"\"" in body) {
                response.send(200, """{"id":"relay-1","token":"token-1","name":"Home"}""".toByteArray(), "application/json")
            } else {
                response.sendText(403, "Enter the code from the server's Away page.")
            }
        }.use { home ->
            val pairing = Upstream.pair(PairLink.parse("", home.base), "Tablet", HttpClient())
            assertEquals(Pairing(home.base, "relay-1", "token-1", "Home"), pairing)
        }
    }

    /** Searching at home finds the server, not other media servers or relays, which answer the same search. */
    @Test
    fun findsTheServerButNotRelays() {
        fun description(name: String, maker: String) = """<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device>
            <deviceType>urn:schemas-upnp-org:device:MediaServer:1</deviceType><friendlyName>$name</friendlyName>
            <manufacturer>$maker</manufacturer></device></root>"""
        FakeServer { request, response ->
            when (request.path) {
                "/server.xml" -> response.sendText(200, description("Home", "StreamBox"))
                "/relay.xml" -> response.sendText(200, description("Home (via laptop)", "StreamBox"))
                "/nas.xml" -> response.sendText(200, description("NAS", "Synology"))
                else -> response.sendText(404, "not found")
            }
        }.use { devices ->
            val found = findServers(HttpClient()) {
                setOf("/server.xml", "/relay.xml", "/nas.xml", "/missing.xml").map { devices.base + it }.toSet()
            }
            assertEquals(listOf(FoundServer("Home", devices.base)), found)
        }
    }

    @Test
    fun parsesByteRanges() {
        assertEquals(0L to 99L, Relay.parseRange("bytes=0-99", 1000))
        assertEquals(500L to 999L, Relay.parseRange("bytes=500-", 1000))
        assertEquals(900L to 999L, Relay.parseRange("bytes=-100", 1000))
        assertEquals(990L to 999L, Relay.parseRange("bytes=990-5000", 1000))
        assertEquals(Relay.INVALID_RANGE, Relay.parseRange("bytes=1000-", 1000))
        assertNull(Relay.parseRange(null, 1000))
        assertNull(Relay.parseRange("bytes=0-1,5-6", 1000))
        assertNull(Relay.parseRange("items=0-1", 1000))
    }

    @Test
    fun namesClientsAndRefusesAdminPaths() {
        assertEquals("Samsung TV", Relay.clientName("SEC_HHP_[TV] Samsung Q60 Series/1.0 DLNADOC/1.50"))
        assertEquals("LG TV", Relay.clientName("Linux/3.10 UPnP/1.0 LGE_DLNA_SDK/1.6.0"))
        assertEquals("device", Relay.clientName(""))
        for (path in listOf("/ui/delete", "/ui/restart", "/ui/away", "/ui/away/disconnect", "/relay/pair")) {
            assertEquals(path, true, Relay.adminOnly(path))
        }
        assertEquals(false, Relay.adminOnly("/ui"))
        assertEquals(false, Relay.adminOnly("/files/123"))
    }

    @Test
    fun readsTheServersQualityChoice() {
        val media = json.decodeFromString(
            RemoteMedia.serializer(),
            """{"url":"http://x/convert/720p/42","title":"Episode","mime":"video/mpeg","metadata":"","next":"",""" +
                """"quality":"720p","note":"Playing at 720p.","bitrate":8000000,"duration":2820,"later":true}""",
        )
        assertEquals("720p", media.quality)
        assertEquals("Playing at 720p.", media.note)
        assertEquals(8e6, media.bitrate, 0.0)
        // An older server sends neither.
        val old = json.decodeFromString(RemoteMedia.serializer(), """{"url":"http://x/files/42","title":"Episode"}""")
        assertEquals("", old.note)
    }

    @Test
    fun waitsForTheBufferOnASlowLink() {
        val episode = 47 * 60.0
        val size = (episode * 6e6 / 8).toLong() // 6 Mbps
        assertEquals(0L, startDelay(size, episode, 7.8e6 + 1))
        // 1.3 times 2,115 MB over 5 Mbps is 4,399 s, less 2,820 s of playback.
        assertEquals(1_579_200.0, startDelay(size, episode, 5e6).toDouble(), 1000.0)
        assertEquals(0L, startDelay(size / 2, episode, 5e6))
        assertEquals(0L, startDelay(size, episode, 0.0))
        assertEquals(0L, startDelay(0, episode, 1e6))
    }

    @Test
    fun tellsHowSoonAVideoPlays() {
        val episode = 47 * 60.0
        val size = (episode * 6e6 / 8).toLong()
        assertEquals(Playability.Ready, Playability.of(true, 0.0, 0, 0f, 0.0))
        assertNull("unknown duration", Playability.of(false, 0.0, size, 0f, 5e6))
        assertNull("speed not measured", Playability.of(false, episode, size, 0f, 0.0))
        assertEquals(Playability.Now, Playability.of(false, episode, size, 0f, 8e6))
        assertEquals(Playability.StartsIn(27), Playability.of(false, episode, size, 0f, 5e6))
        assertEquals(Playability.Now, Playability.of(false, episode, size, 0.5f, 5e6))
    }
}
