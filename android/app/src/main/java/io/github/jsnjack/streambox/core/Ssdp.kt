package io.github.jsnjack.streambox.core

import java.io.IOException
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.Inet4Address
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.MulticastSocket
import java.net.NetworkInterface
import java.net.SocketTimeoutException

private const val SSDP_HOST = "239.255.255.250"
private const val SSDP_PORT = 1900
private const val MAX_AGE = 1800
// Short on purpose: a TV that wakes after a missed byebye/alive pair sees
// the new identity within this time.
private const val ALIVE_MS = 10_000L
private const val SERVER = "Android UPnP/1.0 StreamBox/1.0"

/** Returns a header from an SSDP message, case-insensitively. */
fun ssdpHeader(message: String, name: String): String {
    val prefix = name.uppercase() + ":"
    for (line in message.split("\r\n")) {
        if (line.uppercase().startsWith(prefix)) return line.substring(prefix.length).trim()
    }
    return ""
}

/**
 * Announces the server under the relay's identity on one network, every
 * ten seconds and in answer to searches, as a UPnP MediaServer.
 */
class SsdpAnnouncer(
    private val iface: NetworkInterface,
    /** Binds the socket to the shared network, past a VPN that takes all traffic. */
    private val bind: (DatagramSocket) -> Unit = {},
) {
    @Volatile
    private var uuid = ""

    @Volatile
    private var location = ""
    private var socket: MulticastSocket? = null
    private val group = InetAddress.getByName(SSDP_HOST)

    @Volatile
    private var running = false
    private val threads = ArrayList<Thread>()

    private fun entries(uuid: String) = listOf(
        "upnp:rootdevice" to "uuid:$uuid::upnp:rootdevice",
        "uuid:$uuid" to "uuid:$uuid",
        "urn:schemas-upnp-org:device:MediaServer:1" to "uuid:$uuid::urn:schemas-upnp-org:device:MediaServer:1",
        "urn:schemas-upnp-org:service:ContentDirectory:1" to "uuid:$uuid::urn:schemas-upnp-org:service:ContentDirectory:1",
        "urn:schemas-upnp-org:service:ConnectionManager:1" to "uuid:$uuid::urn:schemas-upnp-org:service:ConnectionManager:1",
    )

    /** Starts announcing; throws when port 1900 cannot be opened. */
    fun start(uuid: String, location: String) {
        this.uuid = uuid
        this.location = location
        val multicast = MulticastSocket(null)
        multicast.reuseAddress = true
        multicast.bind(InetSocketAddress(SSDP_PORT))
        bind(multicast)
        multicast.networkInterface = iface
        multicast.timeToLive = 4
        multicast.soTimeout = 1000
        multicast.joinGroup(InetSocketAddress(group, SSDP_PORT), iface)
        socket = multicast
        running = true
        threads += Thread({ receive(multicast) }, "ssdp-receive").apply { isDaemon = true; start() }
        threads += Thread({ announce() }, "ssdp-alive").apply { isDaemon = true; start() }
    }

    private fun announce() {
        while (running) {
            notify(true, uuid, location)
            try {
                Thread.sleep(ALIVE_MS)
            } catch (_: InterruptedException) {
                return
            }
        }
    }

    private fun receive(multicast: MulticastSocket) {
        val buffer = ByteArray(2048)
        while (running) {
            val packet = DatagramPacket(buffer, buffer.size)
            try {
                multicast.receive(packet)
            } catch (_: SocketTimeoutException) {
                continue
            } catch (e: IOException) {
                if (running) Log.debug("ssdp: receive: ${e.message}")
                continue
            }
            val message = String(packet.data, 0, packet.length, Charsets.ISO_8859_1)
            if (!message.startsWith("M-SEARCH")) continue
            val st = ssdpHeader(message, "ST")
            if (st.isEmpty()) continue
            for ((nt, usn) in entries(uuid)) {
                if (st != "ssdp:all" && st != nt) continue
                val reply = "HTTP/1.1 200 OK\r\nCACHE-CONTROL: max-age=$MAX_AGE\r\nEXT:\r\nLOCATION: $location\r\n" +
                    "SERVER: $SERVER\r\nST: $nt\r\nUSN: $usn\r\n\r\n"
                send(reply, packet.socketAddress as InetSocketAddress)
            }
        }
    }

    private fun send(message: String, to: InetSocketAddress) {
        val bytes = message.toByteArray(Charsets.ISO_8859_1)
        try {
            socket?.send(DatagramPacket(bytes, bytes.size, to))
        } catch (e: IOException) {
            Log.debug("ssdp: send to $to: ${e.message}")
        }
    }

    private fun notify(alive: Boolean, uuid: String, location: String) {
        val to = InetSocketAddress(group, SSDP_PORT)
        for ((nt, usn) in entries(uuid)) {
            val message = if (alive) {
                "NOTIFY * HTTP/1.1\r\nHOST: $SSDP_HOST:$SSDP_PORT\r\nCACHE-CONTROL: max-age=$MAX_AGE\r\nLOCATION: $location\r\n" +
                    "NT: $nt\r\nNTS: ssdp:alive\r\nSERVER: $SERVER\r\nUSN: $usn\r\n\r\n"
            } else {
                "NOTIFY * HTTP/1.1\r\nHOST: $SSDP_HOST:$SSDP_PORT\r\nNT: $nt\r\nNTS: ssdp:byebye\r\nUSN: $usn\r\n\r\n"
            }
            send(message, to)
        }
    }

    /** Says byebye for the old identity and alive for the new one. */
    fun updateIdentity(uuid: String, location: String) {
        val old = this.uuid
        notify(false, old, this.location)
        Thread.sleep(200)
        this.uuid = uuid
        this.location = location
        notify(true, uuid, location)
    }

    /** Says byebye and stops. */
    fun stop() {
        if (!running) return
        notify(false, uuid, location)
        running = false
        threads.forEach { it.interrupt() }
        runCatching { socket?.leaveGroup(InetSocketAddress(group, SSDP_PORT), iface) }
        runCatching { socket?.close() }
        threads.clear()
    }
}

/**
 * Searches for TVs that accept playback commands (MediaRenderers) and
 * returns the description URLs they answer with.
 */
fun searchRenderers(iface: NetworkInterface?, waitMs: Long = 2500, bind: (DatagramSocket) -> Unit = {}): Set<String> =
    ssdpSearch("urn:schemas-upnp-org:device:MediaRenderer:1", iface, waitMs, bind = bind)

/**
 * Sends an SSDP M-SEARCH for [target] and returns the description URLs
 * (LOCATION) of the devices that answer within [waitMs]. It asks the
 * multicast group, and each of [hosts] directly: a server that the
 * network's multicast does not reach still answers a direct question.
 */
fun ssdpSearch(
    target: String,
    iface: NetworkInterface?,
    waitMs: Long = 2500,
    hosts: List<InetAddress> = emptyList(),
    port: Int = SSDP_PORT,
    bind: (DatagramSocket) -> Unit = {},
): Set<String> {
    fun request(host: String, mx: String) = ("M-SEARCH * HTTP/1.1\r\nHOST: $host:$port\r\nMAN: \"ssdp:discover\"\r\n$mx" +
        "ST: $target\r\nUSER-AGENT: $SERVER\r\n\r\n").toByteArray(Charsets.ISO_8859_1)

    fun packet(bytes: ByteArray, to: InetAddress) = DatagramPacket(bytes, bytes.size, InetSocketAddress(to, port))
    // Only a multicast search has an MX: it spreads out the answers.
    val packets = listOf(packet(request(SSDP_HOST, "MX: 2\r\n"), InetAddress.getByName(SSDP_HOST))) +
        hosts.map { packet(request(it.hostAddress.orEmpty(), ""), it) }
    val locations = LinkedHashSet<String>()
    MulticastSocket(0).use { socket ->
        bind(socket)
        if (iface != null) socket.networkInterface = iface
        socket.timeToLive = 4
        // Questions to addresses nobody has wait in the buffer until Android
        // gives up on them; a full one would hold up the rest.
        runCatching { socket.sendBufferSize = 1 shl 20 }

        fun ask() {
            var failure: IOException? = null
            val sent = packets.count { packet ->
                try {
                    socket.send(packet)
                    true
                } catch (e: IOException) {
                    failure = e
                    false
                }
            }
            if (sent == 0) failure?.let { throw it }
        }
        val deadline = System.currentTimeMillis() + waitMs
        ask()
        // UDP may drop a packet; ask twice.
        val again = System.currentTimeMillis() + 300
        var asked = false
        val buffer = ByteArray(4096)
        while (true) {
            val now = System.currentTimeMillis()
            if (now >= deadline) break
            if (!asked && now >= again) {
                ask()
                asked = true
            }
            val until = if (asked) deadline else minOf(again, deadline)
            socket.soTimeout = (until - System.currentTimeMillis()).toInt().coerceAtLeast(1)
            val answer = DatagramPacket(buffer, buffer.size)
            try {
                socket.receive(answer)
            } catch (_: SocketTimeoutException) {
                continue
            }
            val location = ssdpHeader(String(answer.data, 0, answer.length, Charsets.ISO_8859_1), "LOCATION")
            if (location.startsWith("http://")) locations += location
        }
    }
    return locations
}

/**
 * The other addresses on [address]'s network, to ask each directly. A
 * network larger than a /24 gives only the /24 around [address].
 */
fun neighbours(address: Inet4Address, prefixLength: Int): List<InetAddress> {
    val own = address.address.fold(0) { bits, byte -> (bits shl 8) or (byte.toInt() and 0xff) }
    val hostBits = 32 - prefixLength.coerceIn(24, 32)
    if (hostBits < 2) return emptyList()
    val network = own and (-1 shl hostBits)
    return (1 until (1 shl hostBits) - 1).map { network or it }.filter { it != own }.map { host ->
        InetAddress.getByAddress(ByteArray(4) { i -> (host ushr (24 - 8 * i)).toByte() })
    }
}
