package io.github.jsnjack.streambox.core

import org.junit.Assert.assertEquals
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.Collections

class ControllerTest {
    private fun fault(code: Int) = """<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
        <s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail>
        <UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>$code</errorCode><errorDescription>no</errorDescription></UPnPError>
        </detail></s:Fault></s:Body></s:Envelope>"""

    private fun ok(action: String, body: String = "") = """<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
        <u:${action}Response xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">$body</u:${action}Response></s:Body></s:Envelope>"""

    private val media = Media(
        "http://192.168.0.23:8080/files/42", "Episode 1", "video/x-matroska",
        "&lt;res protocolInfo=&quot;http-get:*:video/x-matroska:*&quot;&gt;",
    )

    /** A TV that refuses what [answer] says, recording each action and its metadata. */
    private fun tv(calls: MutableList<String>, answer: (String, String) -> Int) = FakeServer { request, response ->
        val action = request.headers["SOAPACTION"].orEmpty().trim('"').substringAfter('#')
        val body = String(request.readBody())
        val metadata = Xml.parse(body).find("CurrentURIMetaData")?.text.orEmpty()
        calls += if (metadata.isEmpty()) action else "$action $metadata"
        val code = answer(action, metadata)
        if (code == 0) response.send(200, ok(action).toByteArray(), "text/xml") else response.send(500, fault(code).toByteArray(), "text/xml")
    }

    private fun device(server: FakeServer, manufacturer: String = "Samsung Electronics") =
        Device("uuid:tv", "[TV] Samsung", manufacturer, "Q60", "${server.base}/avt", "${server.base}/rc")

    @Test
    fun retriesMatroskaAsXMkvThenWithoutMetadata() {
        val calls = Collections.synchronizedList(mutableListOf<String>())
        tv(calls) { action, metadata ->
            if (action == "SetAVTransportURI" && metadata.isNotEmpty()) UpnpCode.ILLEGAL_MIME else 0
        }.use { server ->
            Controller(HttpClient(), retryWaitMs = 1).play(device(server), media)
        }
        assertEquals(4, calls.size)
        assertTrue(calls[0], calls[0].contains("video/x-matroska"))
        assertTrue(calls[1], calls[1].contains("video/x-mkv"))
        assertEquals(listOf("SetAVTransportURI", "Play"), calls.drop(2))
    }

    @Test
    fun stopsABusyTvAndRetriesPlay() {
        val calls = Collections.synchronizedList(mutableListOf<String>())
        var sets = 0
        var plays = 0
        tv(calls) { action, _ ->
            when (action) {
                "SetAVTransportURI" -> if (sets++ == 0) UpnpCode.TRANSPORT_LOCKED else 0
                "Play" -> if (plays++ < 2) UpnpCode.TRANSITION_NOT_AVAILABLE else 0
                else -> 0
            }
        }.use { server ->
            Controller(HttpClient(), retryWaitMs = 1).play(device(server), media)
        }
        assertEquals(listOf("SetAVTransportURI", "Stop", "SetAVTransportURI", "Play", "Play", "Play"), calls.map { it.substringBefore(' ') })
    }

    @Test
    fun reportsTheAllowPromptAsNotAllowed() {
        tv(mutableListOf()) { _, _ -> UpnpCode.NOT_AUTHORIZED }.use { server ->
            assertThrows(NotAllowedException::class.java) { Controller(HttpClient(), retryWaitMs = 1).play(device(server), media) }
        }
        val (status, failure) = TvApi.explain(Device("a", "TV", "Samsung", "", "http://x/", ""), NotAllowedException())
        assertEquals(502, status)
        assertTrue(failure.hint.orEmpty().contains("Allow"))
    }

    @Test
    fun readsClocks() {
        assertEquals(3723.0, Controller.parseClock("1:02:03"), 0.0)
        assertEquals(0.0, Controller.parseClock("NOT_IMPLEMENTED"), 0.0)
        assertEquals("1:02:03", Controller.clock(3723.4))
    }
}
