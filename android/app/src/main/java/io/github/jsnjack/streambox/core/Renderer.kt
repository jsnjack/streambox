package io.github.jsnjack.streambox.core

import java.io.IOException
import java.net.NetworkInterface
import java.net.URI
import java.util.concurrent.ExecutorService
import java.util.concurrent.Future

// Finds TVs that accept playback commands (UPnP MediaRenderers: LG and
// Samsung TVs are) and drives them with AVTransport and RenderingControl.
// A port of the Go package internal/renderer.

private const val AV_TRANSPORT = "urn:schemas-upnp-org:service:AVTransport:1"
private const val RENDERING = "urn:schemas-upnp-org:service:RenderingControl:1"
private const val STALE_MS = 30_000L
private const val FORGET_MS = 10 * 60_000L

/** UPnP AVTransport error codes that [Controller.play] handles. */
object UpnpCode {
    const val TRANSITION_NOT_AVAILABLE = 701
    const val ILLEGAL_MIME = 714
    const val RESOURCE_NOT_FOUND = 716
    const val TRANSPORT_LOCKED = 705
    const val NOT_AUTHORIZED = 606
    const val SEEK_MODE_NOT_SUPPORTED = 710
    const val INVALID_ARGS = 402
    const val ACTION_FAILED = 501
    const val ARGUMENT_VALUE_INVALID = 600
}

/** A UPnP error from a TV. */
class UpnpException(val code: Int, description: String) : IOException(if (description.isEmpty()) "TV error $code" else "TV error $code: $description")

/** The TV refused or ignored the command while it asks whether to allow this device. */
class NotAllowedException : IOException("the TV did not accept the command")

/** A TV that accepts playback commands. */
data class Device(
    val id: String,
    val name: String,
    val manufacturer: String,
    val model: String,
    val avTransport: String,
    val renderingControl: String,
    val seen: Long = System.currentTimeMillis(),
) {
    val samsung get() = manufacturer.contains("samsung", ignoreCase = true)
    val host: String get() = runCatching { URI(avTransport).host }.getOrNull().orEmpty()
}

/** Reads a device description and returns the MediaRenderer in it. */
fun describeDevice(client: HttpClient, location: String): Device {
    val xml = client.execute("GET", location, readTimeout = 3_000).use { response ->
        if (response.status != 200) throw IOException("description answered ${response.status}")
        response.text(256 * 1024)
    }
    return parseDescription(xml, location)
}

fun parseDescription(xml: String, location: String): Device {
    val root = Xml.parse(xml).find("root") ?: throw IOException("no root element in the description")
    var base = URI(location)
    root.textAt("URLBase").takeIf { it.isNotEmpty() }?.let { text -> runCatching { URI(text) }.getOrNull()?.let { base = it } }
    fun find(device: XmlElement): Device? {
        if (device.textAt("deviceType").startsWith("urn:schemas-upnp-org:device:MediaRenderer:")) {
            var av = ""
            var rendering = ""
            for (service in device.child("serviceList")?.children.orEmpty()) {
                val control = runCatching { base.resolve(service.textAt("controlURL")).toString() }.getOrNull() ?: continue
                val type = service.textAt("serviceType")
                if (type.startsWith("urn:schemas-upnp-org:service:AVTransport:")) av = control
                if (type.startsWith("urn:schemas-upnp-org:service:RenderingControl:")) rendering = control
            }
            val id = device.textAt("UDN")
            if (av.isNotEmpty() && id.isNotEmpty()) {
                val model = "${device.textAt("modelName")} ${device.textAt("modelNumber")}".trim()
                return Device(id, device.textAt("friendlyName").ifEmpty { model }, device.textAt("manufacturer"), model, av, rendering)
            }
        }
        for (child in device.child("deviceList")?.children.orEmpty()) find(child)?.let { return it }
        return null
    }
    return root.child("device")?.let(::find) ?: throw IOException("no MediaRenderer with AVTransport in the description")
}

/** What a TV is doing. Times in seconds. */
data class TvStatus(val state: String, val uri: String = "", val position: Double = 0.0, val duration: Double = 0.0)

/**
 * A video for a TV. [note] is for the person who pressed Play, never sent to
 * the TV; [duration] in seconds, 0 when unknown, sets the buffer to wait for.
 */
data class Media(val url: String, val title: String, val mimeType: String, val metadata: String, val note: String = "", val duration: Double = 0.0)

/** Sends commands to TVs. */
class Controller(private val client: HttpClient, private val retryWaitMs: Long = 500) {
    fun call(controlUrl: String, service: String, action: String, args: List<Pair<String, String>>): Map<String, String> {
        val body = StringBuilder("<?xml version=\"1.0\" encoding=\"utf-8\"?>")
            .append("<s:Envelope xmlns:s=\"http://schemas.xmlsoap.org/soap/envelope/\" s:encodingStyle=\"http://schemas.xmlsoap.org/soap/encoding/\"><s:Body>")
            .append("<u:").append(action).append(" xmlns:u=\"").append(service).append("\">")
        for ((name, value) in args) body.append('<').append(name).append('>').append(Xml.escape(value)).append("</").append(name).append('>')
        body.append("</u:").append(action).append("></s:Body></s:Envelope>")
        val headers = Headers().apply {
            this["Content-Type"] = "text/xml; charset=\"utf-8\""
            this["SOAPACTION"] = "\"$service#$action\""
        }
        val (status, reply) = client.execute("POST", controlUrl, headers, body.toString().toByteArray(), readTimeout = 10_000).use {
            it.status to it.text(64 * 1024)
        }
        if (status == 401 || status == 403) throw NotAllowedException()
        if (status != 200) {
            val fault = runCatching { Xml.parse(reply).find("UPnPError") }.getOrNull()
            val code = fault?.textAt("errorCode")?.toIntOrNull()
            if (code != null) {
                if (code == UpnpCode.NOT_AUTHORIZED) throw NotAllowedException()
                throw UpnpException(code, fault.textAt("errorDescription"))
            }
            throw IOException("$action answered $status")
        }
        val response = Xml.parse(reply).find(action + "Response") ?: return emptyMap()
        return response.children.associate { it.name to it.text }
    }

    private fun action(device: Device, action: String, vararg extra: Pair<String, String>) {
        call(device.avTransport, AV_TRANSPORT, action, listOf("InstanceID" to "0") + extra)
    }

    private fun setUri(device: Device, uri: String, metadata: String) =
        action(device, "SetAVTransportURI", "CurrentURI" to uri, "CurrentURIMetaData" to metadata)

    private fun code(e: Throwable?) = (e as? UpnpException)?.code ?: 0

    private fun refusedDescription(e: Throwable?) = code(e) in setOf(
        UpnpCode.ILLEGAL_MIME, UpnpCode.INVALID_ARGS, UpnpCode.ACTION_FAILED, UpnpCode.ARGUMENT_VALUE_INVALID,
    )

    /**
     * Loads and plays a video. When the TV refuses the description of a
     * Matroska file, it retries as video/x-mkv (older Samsung models) and
     * then without one; a TV that is busy is stopped first.
     */
    fun play(device: Device, media: Media) {
        val attempts = mutableListOf(media.metadata)
        if ("matroska" in media.mimeType) attempts += media.metadata.replace(media.mimeType, "video/x-mkv")
        attempts += ""
        var error: Throwable? = null
        for (metadata in attempts) {
            error = runCatching { setUri(device, media.url, metadata) }.exceptionOrNull()
            if (code(error) == UpnpCode.TRANSPORT_LOCKED || code(error) == UpnpCode.TRANSITION_NOT_AVAILABLE) {
                runCatching { stop(device) }
                error = runCatching { setUri(device, media.url, metadata) }.exceptionOrNull()
            }
            if (error == null || !refusedDescription(error)) break
        }
        error?.let { throw it }
        var tries = 0
        while (true) {
            try {
                action(device, "Play", "Speed" to "1")
                return
            } catch (e: UpnpException) {
                if (tries++ >= 5 || e.code != UpnpCode.TRANSITION_NOT_AVAILABLE) throw e
                Thread.sleep(retryWaitMs)
            }
        }
    }

    fun resume(device: Device) = action(device, "Play", "Speed" to "1")
    fun pause(device: Device) = action(device, "Pause")
    fun stop(device: Device) = action(device, "Stop")

    fun seek(device: Device, seconds: Double) {
        val target = clock(seconds)
        try {
            action(device, "Seek", "Unit" to "REL_TIME", "Target" to target)
        } catch (e: UpnpException) {
            if (e.code != UpnpCode.SEEK_MODE_NOT_SUPPORTED) throw e
            action(device, "Seek", "Unit" to "ABS_TIME", "Target" to target)
        }
    }

    fun status(device: Device): TvStatus {
        val transport = call(device.avTransport, AV_TRANSPORT, "GetTransportInfo", listOf("InstanceID" to "0"))
        val state = transport["CurrentTransportState"].orEmpty()
        val position = runCatching { call(device.avTransport, AV_TRANSPORT, "GetPositionInfo", listOf("InstanceID" to "0")) }
            .getOrNull() ?: return TvStatus(state)
        return TvStatus(state, position["TrackURI"].orEmpty(), parseClock(position["RelTime"]), parseClock(position["TrackDuration"]))
    }

    fun volume(device: Device): Int {
        if (device.renderingControl.isEmpty()) throw IOException("the TV has no volume control")
        val reply = call(device.renderingControl, RENDERING, "GetVolume", listOf("InstanceID" to "0", "Channel" to "Master"))
        return reply["CurrentVolume"]?.trim()?.toIntOrNull() ?: throw IOException("no volume in the reply")
    }

    fun setVolume(device: Device, volume: Int) {
        if (device.renderingControl.isEmpty()) throw IOException("the TV has no volume control")
        call(device.renderingControl, RENDERING, "SetVolume",
            listOf("InstanceID" to "0", "Channel" to "Master", "DesiredVolume" to volume.coerceIn(0, 100).toString()))
    }

    companion object {
        fun clock(seconds: Double): String {
            val total = seconds.coerceAtLeast(0.0).toLong()
            return "%d:%02d:%02d".format(total / 3600, total / 60 % 60, total % 60)
        }

        fun parseClock(text: String?): Double {
            val parts = text?.trim()?.split(':') ?: return 0.0
            if (parts.size != 3) return 0.0
            var total = 0.0
            for (part in parts) {
                val value = part.toDoubleOrNull() ?: return 0.0
                if (value < 0) return 0.0
                total = total * 60 + value
            }
            return total
        }
    }
}

/** Keeps the TVs found on the shared network. */
class Finder(
    private val client: HttpClient,
    private val executor: ExecutorService,
    private val iface: () -> NetworkInterface?,
    private val search: (NetworkInterface?) -> Set<String> = { searchRenderers(it) },
) {
    private val devices = HashMap<String, Device>()
    private var searched = 0L
    private var running: Future<*>? = null

    val searching: Boolean get() = synchronized(this) { running?.isDone == false }

    /**
     * Returns the known TVs by name, searching first when the last search
     * is older than 30 seconds: in the background, or waiting for it when
     * [wait] is set.
     */
    fun devices(wait: Boolean): List<Device> {
        val task = synchronized(this) {
            if (System.currentTimeMillis() - searched > STALE_MS && running?.isDone != false) {
                running = executor.submit { searchNow() }
            }
            running
        }
        if (wait) runCatching { task?.get() }
        return synchronized(this) { devices.values.sortedBy { it.name } }
    }

    fun refresh() = synchronized(this) { searched = 0 }

    fun get(id: String): Device? = synchronized(this) { devices[id] }

    private fun searchNow() {
        val locations = try {
            search(iface())
        } catch (e: IOException) {
            Log.warn("relay: search for TVs: ${e.message}")
            return
        }
        val found = locations.map { location -> executor.submit<Device?> { runCatching { describeDevice(client, location) }.getOrNull() } }
            .mapNotNull { runCatching { it.get() }.getOrNull() }
        synchronized(this) {
            val now = System.currentTimeMillis()
            searched = now
            for (device in found) devices[device.id] = device
            devices.entries.removeAll { now - it.value.seen > FORGET_MS }
        }
    }
}
