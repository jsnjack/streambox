package io.github.jsnjack.streambox.core

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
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
        assertThrows(IllegalArgumentException::class.java) { PairLink.parse("ABCD-EFGH") }
        assertThrows(IllegalArgumentException::class.java) { PairLink.parse("http://nuc:8080/relay/pair") }
        assertThrows(IllegalArgumentException::class.java) { PairLink.normalizeServer("ftp://nuc") }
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
}
