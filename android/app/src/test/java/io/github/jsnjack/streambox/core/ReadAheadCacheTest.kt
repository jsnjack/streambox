package io.github.jsnjack.streambox.core

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder
import java.io.ByteArrayOutputStream
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicLong

class ReadAheadCacheTest {
    @get:Rule
    val folder = TemporaryFolder()

    // 5.5 blocks: the last block is short.
    private val video = ByteArray((5.5 * (1 shl 20)).toInt()) { (it * 31 % 251).toByte() }
    private val down = AtomicBoolean(false)
    private val prefetched = AtomicLong(0)
    private val qualities = java.util.concurrent.ConcurrentLinkedQueue<String>()

    /** The home server: one video, its description, and a switch that takes it away. */
    private fun home() = FakeServer { request, response ->
        if (down.get()) {
            response.sendText(503, "down")
            return@FakeServer
        }
        when {
            request.path == "/files/42" -> {
                response.headers["Content-Type"] = "video/x-matroska"
                response.headers["Last-Modified"] = "Mon, 01 Jun 2026 10:00:00 GMT"
                response.headers["Accept-Ranges"] = "bytes"
                val range = Relay.parseRange(request.headers["Range"], video.size.toLong())
                val (from, to) = range ?: (0L to video.size - 1L)
                if (range != null) response.headers["Content-Range"] = "bytes $from-$to/${video.size}"
                if (request.headers[PREFETCH_HEADER] != null && request.method == "GET") prefetched.addAndGet(to - from + 1)
                val out = response.stream(if (range != null) 206 else 200, to - from + 1)
                if (request.method == "GET") out.write(video, from.toInt(), (to - from + 1).toInt())
                out.close()
            }
            request.path == "/relay/media" -> {
                qualities += request.query["quality"].orEmpty()
                val base = request.query["base"].orEmpty()
                val media = RemoteMedia(
                    "$base/files/42", "Episode 1", "video/x-matroska",
                    "<DIDL-Lite><item id=\"42\"><res protocolInfo=\"http-get:*:video/x-matroska:*\">$base/files/42</res></item></DIDL-Lite>",
                    "43",
                )
                response.send(200, json.encodeToString(RemoteMedia.serializer(), media).toByteArray(), "application/json")
            }
            else -> response.sendText(404, "not found")
        }
    }

    private fun cache(server: FakeServer): ReadAheadCache {
        val upstream = Upstream(Pairing(server.base, "relay", "token"), "Tablet")
        return ReadAheadCache(folder.root, 1L shl 30, upstream).also { it.start() }
    }

    private fun read(cache: ReadAheadCache, from: Long, to: Long): ByteArray {
        val opened = assertNotNull(cache.describeForTv("42"))
        val out = ByteArrayOutputStream()
        cache.copy(opened!!, from, to, "192.168.0.50", out)
        return out.toByteArray()
    }

    private fun assertNotNull(value: ReadAheadCache.Opened?): ReadAheadCache.Opened? {
        org.junit.Assert.assertNotNull("the cache does not know the video", value)
        return value
    }

    @Test
    fun servesTheTvAndKeepsTheVideoForLater() {
        home().use { server ->
            val cache = cache(server)
            assertArrayEquals(video.copyOfRange(1000, 3_000_000), read(cache, 1000, 2_999_999))
            assertArrayEquals(video, read(cache, 0, video.size - 1L))
            assertTrue("downloads are tagged as prefetch", prefetched.get() >= video.size)
            assertTrue(eventually { cache.stats().readyIds.contains("42") })
            assertTrue(eventually { cache.offlineMedia("42", "http://x") != null })
            // The cache keeps the original, so it keeps the original's description.
            assertEquals(listOf("original"), qualities.distinct())
            cache.stop()

            // The server goes away: the kept copy still plays, and Play on TV
            // still has the description, under the TV-facing address.
            down.set(true)
            val again = cache(server)
            assertArrayEquals(video, read(again, 0, video.size - 1L))
            val media = again.offlineMedia("42", "http://192.168.0.23:8080")!!
            assertEquals("http://192.168.0.23:8080/files/42", media.url)
            assertEquals("Episode 1", media.title)
            assertEquals("video/x-matroska", media.mimeType)
            assertTrue(media.metadata, media.metadata.contains(">http://192.168.0.23:8080/files/42<"))
            assertEquals("43", again.nextOf("42"))
            again.stop()
        }
    }

    /** A held video downloads whole, and the wait falls as it arrives. */
    @Test
    fun holdsUntilTheRestCanArrive() {
        home().use { server ->
            val cache = cache(server)
            // 5.5 MiB lasting 10 s over 1 Mbps: 1.3 × 46 s, less 10 s.
            val first = cache.hold("42", 10.0, 1e6)
            assertTrue("first wait $first", first in 40_000L..60_000L)
            assertTrue(eventually { cache.stats().readyIds.contains("42") })
            assertEquals(0L, cache.hold("42", 10.0, 1e6))
            cache.stop()
        }
    }

    @Test
    fun recordsWhatTheTvRead() {
        home().use { server ->
            val cache = cache(server)
            read(cache, 0, video.size - 1L)
            val played = cache.takePlayed()
            assertEquals(video.size.toLong(), played.filter { it.id == "42" && it.client == "192.168.0.50" }.sumOf { it.length })
            // The title comes from the server's description, which arrives in the background.
            assertTrue(eventually { cache.offlineMedia("42", "http://x") != null })
            assertEquals(listOf("Episode 1"), cache.markFinished(listOf("42")))
            assertEquals(emptyList<String>(), cache.markFinished(listOf("42")))
            cache.stop()
        }
    }
}
