package io.github.jsnjack.streambox.core

import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.Executors

class GenaTest {
    @Test
    fun subscribesNotifiesAndRefusesUnknownRenewals() {
        val notifications = CopyOnWriteArrayList<Pair<String, String>>()
        FakeServer { request, response ->
            notifications += request.headers["SID"].orEmpty() to String(request.readBody())
            response.send(200)
        }.use { tv ->
            val client = HttpClient()
            val subs = Subscriptions(client, Executors.newCachedThreadPool())
            var updateID = 7L
            FakeServer { request, response -> subs.handle(request, response) { updateID } }.use { relay ->
                val subscribe = Headers().apply {
                    this["CALLBACK"] = "<${tv.base}/notify>"
                    this["NT"] = "upnp:event"
                }
                val sid = client.execute("SUBSCRIBE", "${relay.base}/contentdirectory/events", subscribe).use {
                    assertEquals(200, it.status)
                    it.headers["SID"].orEmpty()
                }
                assertTrue(sid.startsWith("uuid:"))
                assertTrue("initial NOTIFY", eventually { notifications.any { it.first == sid && "<SystemUpdateID>7</SystemUpdateID>" in it.second } })

                updateID = 8
                subs.notifyAll(8)
                assertTrue("NOTIFY on change", eventually { notifications.any { "<SystemUpdateID>8</SystemUpdateID>" in it.second } })

                val renew = Headers().apply { this["SID"] = "uuid:unknown" }
                client.execute("SUBSCRIBE", "${relay.base}/contentdirectory/events", renew).use { assertEquals(412, it.status) }
            }
            client.close()
        }
    }
}
