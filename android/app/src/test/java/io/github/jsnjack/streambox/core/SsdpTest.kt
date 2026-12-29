package io.github.jsnjack.streambox.core

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Assume.assumeTrue
import org.junit.Test
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.Inet4Address
import java.net.InetAddress
import java.net.NetworkInterface
import kotlin.concurrent.thread

class SsdpTest {
    /** The home server of 2026-12: it answered direct searches, but multicast did not reach it. */
    @Test
    fun `finds a server that only a direct search reaches`() {
        val loopback = InetAddress.getByName("127.0.0.1")
        DatagramSocket(0, loopback).use { server ->
            thread(isDaemon = true) {
                val packet = DatagramPacket(ByteArray(2048), 2048)
                while (runCatching { server.receive(packet) }.isSuccess) {
                    if (ssdpHeader(String(packet.data, 0, packet.length), "ST") != MEDIA_SERVER) continue
                    val answer = "HTTP/1.1 200 OK\r\nLOCATION: http://127.0.0.1:9/device.xml\r\n\r\n".toByteArray()
                    server.send(DatagramPacket(answer, answer.size, packet.socketAddress))
                }
            }
            val lo = NetworkInterface.getByInetAddress(loopback)
            val found = ssdpSearch(MEDIA_SERVER, lo, waitMs = 600, hosts = listOf(loopback), port = server.localPort)
            assertEquals(setOf("http://127.0.0.1:9/device.xml"), found)
        }
    }

    @Test
    fun `neighbours are the other addresses of the network`() {
        fun of(address: String, prefix: Int) = neighbours(InetAddress.getByName(address) as Inet4Address, prefix).map { it.hostAddress }
        val home = of("192.168.178.28", 24)
        assertEquals(253, home.size)
        assertEquals("192.168.178.1", home.first())
        assertEquals("192.168.178.254", home.last())
        assertFalse("192.168.178.28" in home)
        // A larger network: only the /24 around the address.
        assertEquals(253, of("10.1.2.3", 8).size)
        assertTrue("10.1.2.200" in of("10.1.2.3", 8))
        assertEquals(listOf("10.0.0.2"), of("10.0.0.1", 30))
        assertEquals(emptyList<String>(), of("10.0.0.1", 32))
    }

    /** Searches the real network of this machine when STREAMBOX_E2E_FIND names a server's address on it. */
    @Test
    fun `finds the real server at home`() {
        val server = System.getenv("STREAMBOX_E2E_FIND")
        assumeTrue(!server.isNullOrBlank())
        val iface = NetworkInterface.getNetworkInterfaces().toList().first { candidate ->
            candidate.interfaceAddresses.any { it.address is Inet4Address && server.startsWith(it.address.hostAddress.substringBeforeLast('.') + ".") }
        }
        val own = iface.interfaceAddresses.first { it.address is Inet4Address }
        val hosts = neighbours(own.address as Inet4Address, own.networkPrefixLength.toInt())
        val client = HttpClient()
        try {
            val multicastOnly = findServers(client) { ssdpSearch(MEDIA_SERVER, iface) }
            val found = findServers(client) { ssdpSearch(MEDIA_SERVER, iface, hosts = hosts) }
            println("multicast only: $multicastOnly; asking ${hosts.size} addresses too: $found")
            assertTrue("$found", found.any { it.url == "http://$server" })
        } finally {
            client.close()
        }
    }
}
