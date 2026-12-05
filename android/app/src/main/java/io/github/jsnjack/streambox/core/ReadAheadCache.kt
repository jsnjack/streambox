package io.github.jsnjack.streambox.core

import kotlinx.serialization.Serializable
import java.io.File
import java.io.IOException
import java.io.InputStream
import java.io.OutputStream
import java.io.RandomAccessFile
import java.nio.ByteBuffer
import java.nio.channels.FileChannel
import java.util.concurrent.TimeUnit
import java.util.concurrent.locks.ReentrantLock
import kotlin.concurrent.withLock

// Serves videos to the TVs from disk and downloads them from the server
// ahead of the TV, so a slow or unstable VPN does not stall playback. A
// video is a sparse file plus a bitmap of 1 MiB blocks present. Four
// workers download runs of up to 8 MiB, in this order: the block a TV waits
// for; the first and last 4 MiB of a video a TV has open (MP4 and MKV keep
// their index there); the 16 MiB ahead of each TV; the rest of each video
// being watched, ahead of the TV first; pinned videos (Take with you); the
// next episode once the one being watched is complete. A TV that asks for
// bytes not yet here waits for them. Downloads carry X-StreamBox-Prefetch,
// so the server does not count them as watching; the relay reports what the
// TVs read instead. Same design as the Go relay's cache.

private const val BLOCK = 1 shl 20
private const val RUN_BLOCKS = 8
private const val INDEX_BLOCKS = 4
private const val NEAR_AHEAD = 16
private const val WORKERS = 4
private const val WATCH_THRESHOLD = 8L shl 20
private const val WATCHING_MS = 30 * 60_000L
private const val PREPARED_MS = 5 * 60_000L

/**
 * Play on TV starts when the missing bytes would arrive this much faster than
 * needed, so a VPN that slows down for a while does not stall the TV. The
 * server and the Go relay use the same margin.
 */
private const val HOLD_HEADROOM = 1.3
private const val REVALIDATE_MS = 60_000L
private const val HOLD_MS = 5 * 60_000L
private const val FINISHED_IDLE_MS = 30 * 60_000L
private const val REPORT_CHUNK = 4L shl 20
private const val PLAYED_LIMIT = 4096
private const val COPY_BUFFER = 256 * 1024
const val INFO_BASE = "http://127.0.0.1"

private val validId = Regex("^[A-Za-z0-9_-]{1,64}$")

/** Headers the cache keeps from the server's reply and replays to TVs. */
private val keptHeaders = listOf("Content-Type", "Last-Modified", "ETag", "contentFeatures.dlna.org", "transferMode.dlna.org")

class ReadAheadCache(
    private val dir: File,
    @Volatile var limit: Long,
    private val upstream: Upstream,
    /** Runs when a TV starts watching a video: client address, title. */
    var onPlay: (String, String) -> Unit = { _, _ -> },
) {
    private val lock = ReentrantLock()
    private val changed = lock.newCondition()
    private val work = lock.newCondition()
    private val files = HashMap<String, Entry>()
    private val opening = HashSet<String>()
    private val openFailed = HashMap<String, Long>()
    private var played = ArrayList<PlayedEvent>()
    private var total = 0L
    private var downloaded = 0L
    private var sampleBusy = false
    private var pinned: Set<String> = emptySet()
    @Volatile
    private var running = false
    private val threads = ArrayList<Thread>()

    private class Run(val entry: Entry, val first: Int, val last: Int) {
        var cur = first.toLong() * BLOCK
        var done = 0
    }

    private inner class Entry(val id: String, val size: Long, val headers: Map<String, String>, val channel: FileChannel) {
        val blocks = ((size + BLOCK - 1) / BLOCK).toInt()
        val have = java.util.BitSet(blocks)
        val busy = java.util.BitSet(blocks)
        var count = 0
        var bytes = 0L
        val runs = ArrayList<Run>()
        val waits = HashMap<Int, Int>()
        var title = ""
        var next = ""
        /** The server's DIDL description, links under [INFO_BASE]: Play on TV while the server is away. */
        var metadata = ""
        var described = false
        var playhead = 0L
        var lastRead = 0L
        var readBytes = 0L
        var readers = 0
        var prepared = 0L
        var upNext = false
        var finished = false
        var used = System.currentTimeMillis()
        var checked = 0L
        var retryAt = 0L
        var failures = 0
        var dirty = false
        var gone = false
        val announced = HashMap<String, Long>()

        fun blockLen(b: Int) = minOf(BLOCK.toLong(), size - b.toLong() * BLOCK)
        fun complete() = count == blocks
        fun inUse(now: Long) = readers > 0 || now - prepared < PREPARED_MS
        fun watching(now: Long) = now - prepared < PREPARED_MS ||
            readBytes >= WATCH_THRESHOLD && (readers > 0 || now - lastRead < WATCHING_MS)
        fun isPinned() = id in pinned
        fun protected(now: Long) = readers > 0 || runs.isNotEmpty() || waits.isNotEmpty() || inUse(now) || watching(now) ||
            isPinned() || upNext && !finished
        fun name() = title.ifEmpty { "video $id" }

        /** Bytes present from [pos], 0 when the byte at [pos] is not. */
        fun available(pos: Long): Long {
            val b = (pos / BLOCK).toInt()
            if (b < blocks && have[b]) {
                var end = b + 1
                while (end < blocks && end < b + 4 && have[end]) end++
                return minOf(end.toLong() * BLOCK, size) - pos
            }
            for (run in runs) {
                val start = run.first.toLong() * BLOCK
                if (pos >= start && pos < run.cur) return run.cur - pos
            }
            return 0
        }
    }

    @Serializable
    private data class Record(
        val id: String,
        val size: Long,
        val headers: Map<String, String>,
        val title: String = "",
        val next: String = "",
        val metadata: String = "",
        val have: String,
        val used: Long,
        val finished: Boolean = false,
    )

    init {
        dir.mkdirs()
        load()
    }

    private fun file(id: String, ext: String) = File(dir, id + ext)

    private fun load() {
        val names = dir.list()?.toList().orEmpty()
        for (name in names) {
            if (!name.endsWith(".json")) continue
            val id = name.removeSuffix(".json")
            if (!validId.matches(id)) continue
            val entry = runCatching { loadEntry(id) }.getOrNull()
            if (entry == null) {
                removeFiles(id)
                continue
            }
            files[id] = entry
            total += entry.bytes
        }
        for (name in names) {
            if (name.substringBefore('.') !in files) File(dir, name).delete()
        }
    }

    private fun loadEntry(id: String): Entry {
        val record = json.decodeFromString(Record.serializer(), file(id, ".json").readText())
        require(record.id == id && record.size >= 0)
        val data = file(id, ".data")
        require(data.length() == record.size)
        val entry = Entry(id, record.size, record.headers, RandomAccessFile(data, "rw").channel)
        entry.title = record.title
        entry.next = record.next
        entry.metadata = record.metadata
        entry.used = record.used
        entry.finished = record.finished
        entry.described = record.title.isNotEmpty()
        val bits = java.util.BitSet.valueOf(java.util.Base64.getDecoder().decode(record.have))
        for (b in 0 until entry.blocks) {
            if (bits[b]) {
                entry.have.set(b)
                entry.count++
                entry.bytes += entry.blockLen(b)
            }
        }
        return entry
    }

    private fun removeFiles(id: String) {
        for (ext in listOf(".json", ".data", ".json.tmp")) file(id, ext).delete()
    }

    private fun removeLocked(entry: Entry) {
        if (entry.gone) return
        entry.gone = true
        if (files[entry.id] === entry) files.remove(entry.id)
        total -= entry.bytes
        changed.signalAll()
        runCatching { entry.channel.close() }
        removeFiles(entry.id)
    }

    fun start() {
        if (running) return
        running = true
        repeat(WORKERS) { i ->
            threads += Thread({ workLoop() }, "relay-cache-$i").apply { isDaemon = true; start() }
        }
    }

    /** Stops the workers and saves what is cached. */
    fun stop() {
        running = false
        lock.withLock { work.signalAll(); changed.signalAll() }
        threads.forEach { it.interrupt() }
        threads.forEach { it.join(2000) }
        threads.clear()
        save()
    }

    /** Videos to keep and download whole: Take with you. */
    fun setPinned(ids: Set<String>) = lock.withLock {
        pinned = ids
        work.signalAll()
    }

    private fun kick() = lock.withLock { work.signalAll() }

    private fun workLoop() {
        while (running) {
            val job = lock.withLock {
                val found = nextJob(System.currentTimeMillis())
                if (found == null) {
                    runCatching { work.await(1, TimeUnit.SECONDS) }
                    null
                } else {
                    work.signal()
                    found
                }
            } ?: continue
            try {
                run(job)
            } catch (e: InterruptedException) {
                return
            }
        }
    }

    private sealed interface Job
    private class Download(val run: Run) : Job
    private class Open(val id: String) : Job

    private fun claim(entry: Entry, b: Int, max: Int): Download? {
        if (b < 0 || b >= entry.blocks || entry.have[b] || entry.busy[b] || max <= 0) return null
        var last = b + 1
        while (last < entry.blocks && last - b < max && !entry.have[last] && !entry.busy[last]) last++
        entry.busy.set(b, last)
        val run = Run(entry, b, last)
        entry.runs += run
        return Download(run)
    }

    private fun fill(entry: Entry): Download? {
        val start = (entry.playhead / BLOCK).toInt()
        for (b in start until entry.blocks) claim(entry, b, RUN_BLOCKS)?.let { return it }
        for (b in 0 until minOf(start, entry.blocks)) claim(entry, b, RUN_BLOCKS)?.let { return it }
        return null
    }

    private fun nextJob(now: Long): Job? {
        val entries = files.values.filter { now >= it.retryAt }
            .sortedByDescending { maxOf(it.prepared, it.lastRead) }
        for (entry in entries) for (b in entry.waits.keys) claim(entry, b, RUN_BLOCKS)?.let { return it }
        for (entry in entries) {
            if (!entry.inUse(now)) continue
            for (b in 0 until minOf(INDEX_BLOCKS, entry.blocks)) claim(entry, b, INDEX_BLOCKS - b)?.let { return it }
            for (b in maxOf(0, entry.blocks - INDEX_BLOCKS) until entry.blocks) claim(entry, b, entry.blocks - b)?.let { return it }
        }
        for (entry in entries) {
            if (!entry.inUse(now)) continue
            val start = (entry.playhead / BLOCK).toInt()
            for (b in start until minOf(entry.blocks, start + NEAR_AHEAD)) claim(entry, b, RUN_BLOCKS)?.let { return it }
        }
        for (entry in entries) {
            if (entry.watching(now) && !entry.complete()) {
                trimLocked(now, RUN_BLOCKS.toLong() * BLOCK)
                fill(entry)?.let { return it }
            }
        }
        for (id in pinned) {
            val entry = files[id]
            if (entry == null) {
                if (id !in opening && now - (openFailed[id] ?: 0) > 60_000 && validId.matches(id)) {
                    opening += id
                    return Open(id)
                }
                continue
            }
            if (entry.complete() || now < entry.retryAt) continue
            if (!trimLocked(now, entry.size - entry.bytes)) continue
            fill(entry)?.let { return it }
        }
        for (entry in entries) {
            if (!entry.watching(now) || !entry.complete() || entry.next.isEmpty()) continue
            val next = files[entry.next]
            if (next == null) {
                if (entry.next !in opening && now - (openFailed[entry.next] ?: 0) > 60_000) {
                    opening += entry.next
                    return Open(entry.next)
                }
                continue
            }
            if (next.finished || next.complete() || now < next.retryAt) continue
            // The next episode only takes free space or old videos' space.
            if (!trimLocked(now, next.size - next.bytes)) continue
            next.upNext = true
            fill(next)?.let { return it }
        }
        return null
    }

    /**
     * Removes the least recently used videos until [need] more bytes fit,
     * videos watched to the end first, and reports whether they fit.
     */
    private fun trimLocked(now: Long, need: Long): Boolean {
        while (total + need > limit) {
            val victim = files.values.filter { !it.protected(now) }
                .minWithOrNull(compareBy<Entry>({ !it.finished }, { it.used })) ?: return false
            Log.debug("relay cache: evict ${victim.name()}")
            removeLocked(victim)
        }
        return true
    }

    private fun run(job: Job) {
        when (job) {
            is Open -> {
                val result = runCatching { open(job.id) }
                lock.withLock {
                    opening -= job.id
                    result.onSuccess { it.upNext = true }.onFailure { openFailed[job.id] = System.currentTimeMillis() }
                    work.signalAll()
                }
            }
            is Download -> {
                val run = job.run
                val error = runCatching { fetch(run) }.exceptionOrNull()
                if (error is InterruptedException) throw error
                lock.withLock {
                    val entry = run.entry
                    for (b in run.first + run.done until run.last) entry.busy.clear(b)
                    entry.runs.remove(run)
                    when (error) {
                        null -> {
                            entry.failures = 0
                            entry.retryAt = 0
                        }
                        is GoneException, is NotFoundException -> removeLocked(entry)
                        else -> {
                            entry.failures++
                            val backoff = minOf(30_000L, 500L shl minOf(entry.failures, 6))
                            entry.retryAt = System.currentTimeMillis() + backoff
                            Log.debug("relay cache: download ${entry.name()} failed: ${error.message}; retry in $backoff ms")
                        }
                    }
                    changed.signalAll()
                    trimLocked(System.currentTimeMillis(), 0)
                }
            }
        }
    }

    private class GoneException : IOException("the video changed on the server")

    private fun fetch(run: Run) {
        val entry = run.entry
        val start = run.first.toLong() * BLOCK
        val end = minOf(run.last.toLong() * BLOCK, entry.size)
        val headers = Headers()
        headers["Range"] = "bytes=$start-${end - 1}"
        headers[PREFETCH_HEADER] = "1"
        upstream.request("GET", "/files/${entry.id}", headers, readTimeout = 30_000).use { response ->
            when (response.status) {
                206 -> {
                    val range = parseContentRange(response.headers["Content-Range"])
                    if (range != null && range.third != entry.size) throw GoneException()
                    if (range == null || range.first != start || range.second != end - 1) {
                        throw IOException("the server sent ${response.headers["Content-Range"]} for bytes $start-${end - 1}")
                    }
                }
                200 -> {
                    if (response.headers["Content-Length"]?.toLongOrNull() != entry.size) throw GoneException()
                    if (start != 0L) throw IOException("the server ignored the range")
                }
                404, 410 -> throw NotFoundException(entry.id)
                416 -> throw GoneException()
                else -> throw IOException("the server answered ${response.status}")
            }
            val buffer = ByteArray(COPY_BUFFER)
            var pos = start
            while (pos < end && running) {
                val n = readSome(response.body, buffer, minOf(buffer.size.toLong(), end - pos).toInt())
                if (n < 0) throw IOException("the download ended early")
                writeFully(entry.channel, buffer, n, pos)
                pos += n
                progress(run, pos, n)
            }
        }
    }

    /** Reads at least 64 KiB, or to the end of [want]: fewer wake-ups. */
    private fun readSome(input: InputStream, buffer: ByteArray, want: Int): Int {
        var filled = 0
        val enough = minOf(want, 64 * 1024)
        while (filled < enough) {
            val n = input.read(buffer, filled, want - filled)
            if (n < 0) return if (filled > 0) filled else -1
            filled += n
        }
        return filled
    }

    private fun writeFully(channel: FileChannel, buffer: ByteArray, n: Int, at: Long) {
        val data = ByteBuffer.wrap(buffer, 0, n)
        var pos = at
        while (data.hasRemaining()) pos += channel.write(data, pos)
    }

    private fun progress(run: Run, pos: Long, n: Int) = lock.withLock {
        val entry = run.entry
        run.cur = pos
        downloaded += n
        var b = run.first + run.done
        while (b < run.last && b.toLong() * BLOCK + entry.blockLen(b) <= pos) {
            entry.busy.clear(b)
            if (!entry.have[b]) {
                entry.have.set(b)
                entry.count++
                entry.bytes += entry.blockLen(b)
                total += entry.blockLen(b)
            }
            run.done++
            entry.dirty = true
            b++
        }
        changed.signalAll()
    }

    /**
     * Returns the download speed in bits per second over the last call,
     * when the workers were busy throughout; 0 otherwise.
     */
    fun sampleSpeed(seconds: Double): Double = lock.withLock {
        val bytes = downloaded
        downloaded = 0
        val busy = files.values.sumOf { it.runs.size } > 0
        val wasBusy = sampleBusy
        sampleBusy = busy
        if (wasBusy && busy && bytes > 0) bytes * 8 / seconds else 0.0
    }

    val busy: Boolean get() = lock.withLock { sampleBusy }

    private fun head(id: String): Pair<Long, Map<String, String>> {
        val headers = Headers()
        headers[PREFETCH_HEADER] = "1"
        headers["getcontentFeatures.dlna.org"] = "1"
        upstream.request("HEAD", "/files/$id", headers).use { response ->
            if (response.status == 404) throw NotFoundException(id)
            val size = response.headers["Content-Length"]?.toLongOrNull()
            if (response.status != 200 || size == null || size < 0) throw IOException("the server answered ${response.status}")
            val kept = LinkedHashMap<String, String>()
            for (name in keptHeaders) response.headers[name]?.let { kept[name] = it }
            return size to kept
        }
    }

    /**
     * Returns the cache entry for a video, creating it from the server's
     * description. While the server does not answer, it returns what is
     * cached.
     */
    private fun open(id: String): Entry {
        if (!validId.matches(id)) throw NotFoundException(id)
        val now = System.currentTimeMillis()
        lock.withLock {
            val entry = files[id]
            if (entry != null && (now - entry.checked < REVALIDATE_MS || upstream.downSince != 0L)) {
                entry.used = now
                return entry
            }
        }
        val described = runCatching { head(id) }
        lock.withLock {
            var entry = files[id]
            val error = described.exceptionOrNull()
            when {
                error is NotFoundException -> {
                    entry?.let { removeLocked(it) }
                    throw error
                }
                error != null && entry != null -> {
                    entry.used = now
                    return entry
                }
                error != null -> throw error
            }
            val (size, headers) = described.getOrThrow()
            if (entry != null && (entry.size != size || entry.headers["Last-Modified"] != headers["Last-Modified"])) {
                removeLocked(entry)
                entry = null
            }
            if (entry == null) {
                val data = file(id, ".data")
                val raf = RandomAccessFile(data, "rw")
                raf.setLength(0)
                raf.setLength(size)
                entry = Entry(id, size, headers, raf.channel)
                entry.dirty = true
                files[id] = entry
            }
            entry.checked = now
            entry.used = now
            if (!entry.described) {
                entry.described = true
                Thread({ describe(id) }, "relay-describe").apply { isDaemon = true; start() }
            }
            return entry
        }
    }

    private fun describe(id: String) {
        // The cache keeps the original, so it keeps the original's description.
        val media = runCatching { upstream.media(id, INFO_BASE, quality = "original") }
        lock.withLock {
            val entry = files[id] ?: return
            media.onSuccess {
                entry.title = it.title
                entry.next = it.next
                entry.metadata = it.metadata
                entry.dirty = true
                work.signalAll()
            }.onFailure { entry.described = false }
        }
    }

    /** Waits until the byte at [pos] is present and returns how many are. */
    private fun waitFor(entry: Entry, pos: Long, cancelled: () -> Boolean): Long {
        val deadline = System.nanoTime() + HOLD_MS * 1_000_000
        var waiting = -1
        lock.lock()
        try {
            while (true) {
                if (entry.gone) throw IOException("the video changed on the server")
                entry.playhead = pos
                entry.lastRead = System.currentTimeMillis()
                val n = entry.available(pos)
                if (n > 0) return n
                if (waiting < 0) {
                    waiting = (pos / BLOCK).toInt()
                    entry.waits.merge(waiting, 1, Int::plus)
                    // A TV waits now, so retry a failing download at once.
                    entry.retryAt = 0
                    work.signalAll()
                }
                val left = deadline - System.nanoTime()
                if (left <= 0 || cancelled() || !running) throw IOException("no data from the server")
                changed.awaitNanos(minOf(left, 1_000_000_000L))
            }
        } finally {
            if (waiting >= 0) {
                val left = (entry.waits[waiting] ?: 1) - 1
                if (left <= 0) entry.waits.remove(waiting) else entry.waits[waiting] = left
            }
            lock.unlock()
        }
    }

    private fun record(entry: Entry, client: String, offset: Long, length: Long) {
        var announce = false
        var title = ""
        lock.withLock {
            val before = entry.readBytes
            entry.readBytes += length
            if (played.size >= PLAYED_LIMIT) played.removeAt(0)
            played += PlayedEvent(client, entry.id, offset, length)
            val now = System.currentTimeMillis()
            if (before < WATCH_THRESHOLD && entry.readBytes >= WATCH_THRESHOLD && now - (entry.announced[client] ?: 0) > WATCHING_MS) {
                entry.announced[client] = now
                announce = true
                title = entry.name()
                work.signalAll()
            }
        }
        if (announce) onPlay(client, title)
    }

    /** The response headers and size of a video, for HEAD and range checks. */
    class Opened internal constructor(val size: Long, val headers: Map<String, String>, internal val key: Any)

    /** Opens a video for a TV; null when the server does not have it. */
    fun describeForTv(id: String): Opened? = try {
        val entry = open(id)
        Opened(entry.size, entry.headers, entry)
    } catch (e: NotFoundException) {
        null
    }

    /**
     * Copies bytes [from, to] of an opened video to [out], waiting for data
     * that has not arrived, and records what the TV read.
     */
    fun copy(opened: Opened, from: Long, to: Long, client: String, out: OutputStream, cancelled: () -> Boolean = { false }) {
        @Suppress("UNCHECKED_CAST")
        val entry = opened.key as Entry
        lock.withLock {
            if (entry.lastRead != 0L && System.currentTimeMillis() - entry.lastRead > WATCHING_MS && entry.readers == 0) entry.readBytes = 0
            entry.readers++
            entry.used = System.currentTimeMillis()
        }
        val buffer = ByteBuffer.allocate(COPY_BUFFER)
        var pos = from
        var runStart = from
        try {
            while (pos <= to) {
                val available = waitFor(entry, pos, cancelled)
                val n = minOf(available, to - pos + 1, COPY_BUFFER.toLong()).toInt()
                buffer.clear().limit(n)
                var read = 0
                while (read < n) {
                    val got = entry.channel.read(buffer, pos + read)
                    if (got < 0) throw IOException("cache file ended early")
                    read += got
                }
                out.write(buffer.array(), 0, n)
                pos += n
                if (pos - runStart >= REPORT_CHUNK) {
                    record(entry, client, runStart, pos - runStart)
                    runStart = pos
                }
            }
            out.flush()
        } finally {
            if (pos > runStart) record(entry, client, runStart, pos - runStart)
            lock.withLock { entry.readers-- }
        }
    }

    /**
     * Starts downloading a video before it goes to a TV and waits up to 15
     * seconds for its first and last blocks: Samsung TVs give up at once
     * when the first bytes are slow.
     */
    fun prepare(id: String) {
        val entry = runCatching { open(id) }.getOrNull() ?: return
        val deadline = System.nanoTime() + 15_000_000_000L
        lock.withLock {
            entry.prepared = System.currentTimeMillis()
            entry.playhead = 0
            entry.retryAt = 0
            work.signalAll()
            while (!entry.gone && entry.blocks > 0 && !(entry.have[0] && entry.have[entry.blocks - 1])) {
                val left = deadline - System.nanoTime()
                if (left <= 0) return
                changed.awaitNanos(left)
            }
        }
    }

    /**
     * Keeps a video downloading for a TV that will play it from the start,
     * and returns how many milliseconds the TV should wait so that playback
     * does not catch up with the download ([startDelay]); 0 when it can
     * start now or that is unknown.
     */
    fun hold(id: String, durationSeconds: Double, speed: Double): Long {
        val entry = runCatching { open(id) }.getOrNull() ?: return 0
        val missing = lock.withLock {
            entry.prepared = System.currentTimeMillis()
            entry.playhead = 0
            entry.retryAt = 0
            work.signalAll()
            entry.size - entry.bytes
        }
        return startDelay(missing, durationSeconds, speed)
    }

    fun takePlayed(): List<PlayedEvent> = lock.withLock {
        val events = played
        played = ArrayList()
        events
    }

    fun returnPlayed(events: List<PlayedEvent>) = lock.withLock {
        val merged = ArrayList(events)
        merged.addAll(played)
        played = ArrayList(merged.takeLast(PLAYED_LIMIT))
    }

    /** Records videos the server marked watched; returns new titles. */
    fun markFinished(ids: List<String>): List<String> = lock.withLock {
        ids.mapNotNull { id ->
            files[id]?.takeIf { !it.finished }?.let {
                it.finished = true
                it.dirty = true
                it.name()
            }
        }
    }

    /** Removes videos watched to the end that nobody read for a while. */
    fun sweep() = lock.withLock {
        val now = System.currentTimeMillis()
        for (entry in files.values.toList()) {
            if (entry.finished && !entry.protected(now) && now - entry.lastRead > FINISHED_IDLE_MS && now - entry.used > FINISHED_IDLE_MS) {
                removeLocked(entry)
            }
        }
    }

    /**
     * Describes a cached video for Play on TV from what the cache kept,
     * for when the server does not answer; null when it has too little.
     */
    fun offlineMedia(id: String, base: String): Media? = lock.withLock {
        val entry = files[id] ?: return null
        if (entry.metadata.isEmpty() || entry.blocks == 0 || !entry.have[0]) return null
        val mime = entry.headers["Content-Type"].orEmpty()
        Media("$base/files/$id", entry.name(), mime, entry.metadata.replace(INFO_BASE, base))
    }

    /** The video after [id] as the server last described it, or "". */
    fun nextOf(id: String): String = lock.withLock { files[id]?.next.orEmpty() }

    data class Stats(val cached: Long, val ready: Int, val readyIds: Set<String>, val progress: Map<String, Float>)

    fun stats(): Stats = lock.withLock {
        val ready = files.values.filter { it.complete() }
        Stats(total, ready.size, ready.map { it.id }.toSet(), files.values.associate { it.id to if (it.blocks == 0) 1f else it.count.toFloat() / it.blocks })
    }

    /** Writes the entries that changed: data first, then the bitmap that says it is there. */
    fun save() {
        val pending = lock.withLock {
            files.values.filter { it.dirty && !it.gone }.map { entry ->
                entry.dirty = false
                entry to Record(entry.id, entry.size, entry.headers, entry.title, entry.next, entry.metadata,
                    java.util.Base64.getEncoder().encodeToString(entry.have.toByteArray()), entry.used, entry.finished)
            }
        }
        for ((entry, record) in pending) {
            try {
                entry.channel.force(false)
                val tmp = file(entry.id, ".json.tmp")
                tmp.writeText(json.encodeToString(Record.serializer(), record))
                if (!tmp.renameTo(file(entry.id, ".json"))) throw IOException("rename ${tmp.name}")
            } catch (e: IOException) {
                Log.warn("relay cache: save ${entry.id}: ${e.message}")
            }
        }
    }

    /** Removes every cached video. */
    fun clear() = lock.withLock {
        val now = System.currentTimeMillis()
        for (entry in files.values.toList()) if (entry.readers == 0 && entry.runs.isEmpty() && !entry.inUse(now)) removeLocked(entry)
    }

    companion object {
        /** Parses "bytes first-last/total". */
        fun parseContentRange(value: String?): Triple<Long, Long, Long>? {
            val rest = value?.removePrefix("bytes ")?.takeIf { it != value } ?: return null
            val span = rest.substringBefore('/', "")
            val total = rest.substringAfter('/', "").toLongOrNull() ?: return null
            val first = span.substringBefore('-', "").toLongOrNull() ?: return null
            val last = span.substringAfter('-', "").toLongOrNull() ?: return null
            return if (first <= last && last < total) Triple(first, last, total) else null
        }
    }
}

/**
 * How many milliseconds playback of a video lasting [durationSeconds]
 * should wait for its [missing] bytes, arriving at [speed] bits per second:
 * the time they take, with [HOLD_HEADROOM] for a VPN that varies, less the
 * duration. 0 when that is not positive or unknown.
 */
fun startDelay(missing: Long, durationSeconds: Double, speed: Double): Long {
    if (missing <= 0 || durationSeconds <= 0 || speed <= 0) return 0
    val wait = missing * 8.0 * HOLD_HEADROOM / speed - durationSeconds
    return if (wait > 0) (wait * 1000).toLong() else 0
}
