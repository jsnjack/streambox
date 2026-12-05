package io.github.jsnjack.streambox.core

import java.util.UUID
import java.util.concurrent.ExecutorService

private const val TIMEOUT_SECONDS = 1800

/**
 * UPnP event subscriptions (GENA). The relay answers the TVs' SUBSCRIBE
 * itself, because the server cannot reach their callback URLs, and sends
 * them the server's SystemUpdateID.
 */
class Subscriptions(private val client: HttpClient, private val executor: ExecutorService) {
    private class Subscription(val callback: String, var expiry: Long, var seq: Long = 0)

    private val subs = HashMap<String, Subscription>()

    /** Answers SUBSCRIBE, renewal and UNSUBSCRIBE; [current] is the SystemUpdateID. */
    fun handle(request: ServerRequest, response: ServerResponse, current: () -> Long) {
        when (request.method) {
            "SUBSCRIBE" -> {
                val callback = request.headers["CALLBACK"]?.trim()?.removePrefix("<")?.substringBefore('>').orEmpty()
                if (callback.isEmpty()) {
                    val sid = request.headers["SID"].orEmpty()
                    val renewed = synchronized(subs) {
                        subs[sid]?.also { it.expiry = System.currentTimeMillis() + TIMEOUT_SECONDS * 1000L } != null
                    }
                    if (!renewed) {
                        response.send(412)
                        return
                    }
                    response.headers["SID"] = sid
                    response.headers["TIMEOUT"] = "Second-$TIMEOUT_SECONDS"
                    response.send(200)
                    return
                }
                val sid = "uuid:" + UUID.randomUUID()
                synchronized(subs) {
                    val now = System.currentTimeMillis()
                    subs.entries.removeAll { it.value.expiry < now }
                    subs[sid] = Subscription(callback, now + TIMEOUT_SECONDS * 1000L)
                }
                response.headers["SID"] = sid
                response.headers["TIMEOUT"] = "Second-$TIMEOUT_SECONDS"
                response.send(200)
                executor.execute { if (!notifyOne(sid, current())) remove(sid) }
            }
            "UNSUBSCRIBE" -> {
                remove(request.headers["SID"].orEmpty())
                response.send(200)
            }
            else -> response.send(405)
        }
    }

    private fun remove(sid: String) = synchronized(subs) { subs.remove(sid) }

    /** Sends [updateID] to every subscriber and drops those that fail. */
    fun notifyAll(updateID: Long) {
        val sids = synchronized(subs) {
            val now = System.currentTimeMillis()
            subs.entries.removeAll { it.value.expiry < now }
            subs.keys.toList()
        }
        for (sid in sids) executor.execute { if (!notifyOne(sid, updateID)) remove(sid) }
    }

    private fun notifyOne(sid: String, updateID: Long): Boolean {
        val (callback, seq) = synchronized(subs) {
            val sub = subs[sid] ?: return false
            sub.callback to sub.seq++
        }
        val body = "<?xml version=\"1.0\"?><e:propertyset xmlns:e=\"urn:schemas-upnp-org:event-1-0\">" +
            "<e:property><SystemUpdateID>$updateID</SystemUpdateID></e:property></e:propertyset>"
        val headers = Headers().apply {
            this["Content-Type"] = "text/xml"
            this["NT"] = "upnp:event"
            this["NTS"] = "upnp:propchange"
            this["SID"] = sid
            this["SEQ"] = seq.toString()
        }
        return try {
            client.execute("NOTIFY", callback, headers, body.toByteArray(), readTimeout = 5_000).use { it.readBytes(64 * 1024) }
            true
        } catch (e: Exception) {
            Log.debug("relay: event to $callback failed: ${e.message}")
            false
        }
    }

    val count: Int get() = synchronized(subs) { subs.size }
}
