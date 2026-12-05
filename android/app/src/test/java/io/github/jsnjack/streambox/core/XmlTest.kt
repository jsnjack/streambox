package io.github.jsnjack.streambox.core

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Test

class XmlTest {
    @Test
    fun readsSoapRepliesWithNamespaces() {
        val reply = """<?xml version="1.0"?>
            <!-- a TV's answer -->
            <s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
            <u:GetPositionInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
            <RelTime>0:01:02</RelTime><TrackURI>http://10.0.0.5:8080/files/1?a=1&amp;b=2</TrackURI>
            <TrackMetaData><![CDATA[<DIDL-Lite/>]]></TrackMetaData>
            </u:GetPositionInfoResponse></s:Body></s:Envelope>"""
        val response = Xml.parse(reply).find("GetPositionInfoResponse")!!
        assertEquals("0:01:02", response.textAt("RelTime"))
        assertEquals("http://10.0.0.5:8080/files/1?a=1&b=2", response.textAt("TrackURI"))
        assertEquals("<DIDL-Lite/>", response.textAt("TrackMetaData"))
    }

    @Test
    fun decodesNamedAndNumericEntities() {
        assertEquals("\"'<>&é", Xml.decode("&quot;&#39;&lt;&gt;&amp;&#xE9;"))
    }

    @Test
    fun escapesWithNamedEntitiesOnly() {
        // Samsung TVs show empty folders when replies hold numeric references.
        val escaped = Xml.escape("Tom & \"Jerry\" <1> 'x'")
        assertEquals("Tom &amp; &quot;Jerry&quot; &lt;1&gt; &apos;x&apos;", escaped)
        assertFalse(escaped.contains("&#"))
    }
}
