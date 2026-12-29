package io.github.jsnjack.streambox.ui

import android.app.Application
import android.net.Uri
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import io.github.jsnjack.streambox.R
import io.github.jsnjack.streambox.StreamBoxApplication
import io.github.jsnjack.streambox.core.Device
import io.github.jsnjack.streambox.core.Failure
import io.github.jsnjack.streambox.core.FoundServer
import io.github.jsnjack.streambox.core.HttpClient
import io.github.jsnjack.streambox.core.LibraryList
import io.github.jsnjack.streambox.core.LibraryVideo
import io.github.jsnjack.streambox.core.Log
import io.github.jsnjack.streambox.core.MEDIA_SERVER
import io.github.jsnjack.streambox.core.NotPairedException
import io.github.jsnjack.streambox.core.Pairing
import io.github.jsnjack.streambox.core.PairLink
import io.github.jsnjack.streambox.core.RelayStatus
import io.github.jsnjack.streambox.core.TvApi
import io.github.jsnjack.streambox.core.Upstream
import io.github.jsnjack.streambox.core.findServers
import io.github.jsnjack.streambox.core.json
import io.github.jsnjack.streambox.core.ssdpSearch
import io.github.jsnjack.streambox.platform.AppSettings
import io.github.jsnjack.streambox.platform.AutoShare
import io.github.jsnjack.streambox.platform.Mode
import io.github.jsnjack.streambox.platform.NetworkSnapshot
import io.github.jsnjack.streambox.platform.Networks
import io.github.jsnjack.streambox.platform.Sharing
import io.github.jsnjack.streambox.platform.SharingState
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.flatMapLatest
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.flow.flowOf
import kotlinx.coroutines.flow.flowOn
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.receiveAsFlow
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import java.io.File
import java.net.Inet4Address
import java.net.InetAddress
import java.net.URI
import kotlin.math.ceil

/** Whether the home server answers this device. */
data class ServerCheck(
    val state: State = State.UNKNOWN,
    val name: String = "",
    val latency: Double = 0.0,
    /** The server's IPv4 address, to tell home and an address clash apart. */
    val address: InetAddress? = null,
) {
    enum class State { UNKNOWN, CHECKING, OK, DOWN, NOT_PAIRED }
}

/** Why a search for servers could not run, and what to do about it. */
enum class SearchProblem(val title: Int, val advice: Int) {
    NO_WIFI(R.string.pair_no_wifi, R.string.pair_no_wifi_advice),
    NO_PERMISSION(R.string.pair_no_permission, R.string.pair_no_permission_advice),
    FAILED(R.string.pair_search_failed, R.string.pair_search_failed_advice),
}

data class PairUi(
    val visible: Boolean = false,
    val server: String = "",
    val code: String = "",
    val name: String = "",
    val busy: Boolean = false,
    val error: String? = null,
    /** StreamBox servers that answered on this Wi-Fi: they pair without a code. */
    val found: List<FoundServer> = emptyList(),
    val searching: Boolean = false,
    val searched: Boolean = false,
    /** The network searched, such as 192.168.1.0/24. */
    val network: String = "",
    val problem: SearchProblem? = null,
)

data class LibraryUi(
    val loading: Boolean = false,
    val list: LibraryList? = null,
    /** The list shown is the last one saved: the server did not answer. */
    val stale: Boolean = false,
)

data class TvChoice(
    val video: LibraryVideo,
    val searching: Boolean = true,
    val devices: List<Device> = emptyList(),
    val failure: Failure? = null,
)

/** Messages for the snackbar: a string resource and its arguments, or a text. */
sealed interface Message {
    data class Resource(val id: Int, val args: List<Any> = emptyList()) : Message
    data class Text(val text: String) : Message
}

@OptIn(ExperimentalCoroutinesApi::class)
class AppViewModel(application: Application) : AndroidViewModel(application) {
    private val app = application as StreamBoxApplication
    private val networks = Networks(application)
    private val client = HttpClient(connectTimeout = 5_000, readTimeout = 10_000)
    private val savedLibrary = File(application.filesDir, "library.json")

    val settings: StateFlow<AppSettings> = app.settings.flow
    val sharing: StateFlow<SharingState> = Sharing.state

    val status: StateFlow<RelayStatus?> = Sharing.state
        .flatMapLatest { it.relay?.status ?: flowOf(null) }
        .stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), null)

    val network: StateFlow<NetworkSnapshot> = networks.changes()
        .map { networks.snapshot() }
        .flowOn(Dispatchers.IO)
        .stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), NetworkSnapshot(null, false))

    /** Checks the server every 10 seconds while a screen shows it, and again when the networks change. */
    val server: StateFlow<ServerCheck> = combine(settings.map { it.pairing }.distinctUntilChanged(), network) { pairing, _ -> pairing }
        .flatMapLatest { pairing -> if (pairing == null) flowOf(ServerCheck()) else checks(pairing) }
        .flowOn(Dispatchers.IO)
        .stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), ServerCheck())

    val pair = MutableStateFlow(PairUi(name = settings.value.relayName))
    val library = MutableStateFlow(LibraryUi(list = readSavedLibrary()))
    val tvChoice = MutableStateFlow<TvChoice?>(null)

    /** Set when the app was opened to share, such as from the "tap to share" notification. */
    val shareRequested = MutableStateFlow(false)

    private val messageChannel = Channel<Message>(Channel.BUFFERED)
    val messages: Flow<Message> = messageChannel.receiveAsFlow()

    private fun checks(pairing: Pairing) = flow {
        emit(ServerCheck(ServerCheck.State.CHECKING))
        val address = runCatching { URI(pairing.server).host?.let { InetAddress.getByName(it) } as? Inet4Address }.getOrNull()
        while (true) {
            val upstream = Upstream(pairing, settings.value.relayName, client)
            val check = try {
                val state = upstream.state()
                ServerCheck(ServerCheck.State.OK, pairing.name.ifEmpty { state.name }, upstream.latency, address)
            } catch (e: NotPairedException) {
                ServerCheck(ServerCheck.State.NOT_PAIRED, address = address)
            } catch (e: Exception) {
                ServerCheck(ServerCheck.State.DOWN, address = address)
            }
            emit(check)
            delay(10_000)
        }
    }

    fun say(id: Int, vararg args: Any) {
        messageChannel.trySend(Message.Resource(id, args.toList()))
    }

    // Pairing

    /** Opens the pairing screen, filled in from a streambox://pair or /relay/pair link when there is one. */
    fun openPairing(link: Uri? = null) {
        val parsed = link?.let { runCatching { PairLink.parse(it.toString()) }.getOrNull() }
        pair.value = PairUi(
            visible = true,
            server = parsed?.server ?: settings.value.pairing?.server.orEmpty(),
            code = parsed?.code.orEmpty(),
            name = settings.value.relayName,
        )
    }

    fun editPairing(change: (PairUi) -> PairUi) = pair.update { change(it).copy(error = null) }

    /**
     * Looks for StreamBox servers on this Wi-Fi, so that pairing at home
     * needs no address or code. It asks every address on the Wi-Fi as well
     * as the multicast group, which some routers and servers' firewalls
     * keep from the server.
     */
    fun searchServers() {
        if (pair.value.searching) return
        pair.update { it.copy(searching = true, found = emptyList(), problem = null) }
        viewModelScope.launch(Dispatchers.IO) {
            val local = networks.snapshot().local
            if (local == null) {
                pair.update { it.copy(searching = false, searched = true, network = "", problem = SearchProblem.NO_WIFI) }
                return@launch
            }
            pair.update { it.copy(network = local.cidr) }
            val search = runCatching {
                findServers(client) {
                    ssdpSearch(MEDIA_SERVER, local.shared?.iface, hosts = local.neighbours) { socket -> local.network.bindSocket(socket) }
                }
            }
            search.onFailure { Log.warn("search for servers on ${local.cidr}: $it") }
            pair.update {
                it.copy(
                    searching = false, searched = true, found = search.getOrDefault(emptyList()),
                    problem = if (search.isFailure) SearchProblem.FAILED else null,
                )
            }
        }
    }

    /** The user kept the app from talking to devices on the local network. */
    fun searchDenied() = pair.update { it.copy(searched = true, problem = SearchProblem.NO_PERMISSION) }

    /** Pairs with a server found on this Wi-Fi, which needs no code. */
    fun pairWith(server: FoundServer) {
        pair.update { it.copy(server = server.url, code = "", error = null) }
        pair()
    }

    fun closePairing() = pair.update { it.copy(visible = false, busy = false, error = null) }

    fun pair() {
        val form = pair.value
        if (form.busy) return
        pair.update { it.copy(busy = true, error = null) }
        viewModelScope.launch(Dispatchers.IO) {
            val name = form.name.trim().ifEmpty { settings.value.relayName }
            val result = runCatching {
                // The server field may hold the whole link the Away page shows.
                val link = if ("code=" in form.server) PairLink.parse(form.server) else PairLink.parse(form.code, form.server)
                Upstream.pair(link, name, client)
            }
            result.onSuccess { pairing ->
                Sharing.stop(app)
                app.settings.update { it.copy(pairing = pairing, relayName = name) }
                AutoShare.sync(app)
                pair.value = PairUi(name = name)
                say(R.string.paired, pairing.name.ifEmpty { pairing.server })
                loadLibrary()
            }.onFailure { error ->
                pair.update { it.copy(busy = false, error = error.message ?: error.toString()) }
            }
        }
    }

    fun unpair() {
        Sharing.stop(app)
        app.settings.update { it.copy(pairing = null) }
        AutoShare.sync(app)
        library.value = LibraryUi()
        savedLibrary.delete()
    }

    // Settings

    fun setRelayName(name: String) = app.settings.update { it.copy(relayName = name) }

    fun setCacheGigabytes(gigabytes: Int) = app.settings.update { it.copy(cacheGigabytes = gigabytes) }

    fun setAutoShare(on: Boolean) {
        val local = network.value.local ?: return
        app.settings.update { if (on) it.copy(autoShare = it.autoShare + local.identity) else it.copy(autoShare = it.autoShare - local.identity) }
        AutoShare.sync(app)
    }

    fun forgetAutoShare(network: io.github.jsnjack.streambox.platform.AutoShareNetwork) {
        app.settings.update { it.copy(autoShare = it.autoShare - network) }
        AutoShare.sync(app)
    }

    // Take with you

    private fun readSavedLibrary(): LibraryList? =
        runCatching { json.decodeFromString(LibraryList.serializer(), savedLibrary.readText()) }.getOrNull()

    fun loadLibrary() {
        val pairing = settings.value.pairing ?: return
        if (library.value.loading) return
        library.update { it.copy(loading = true) }
        viewModelScope.launch(Dispatchers.IO) {
            val result = runCatching { Upstream(pairing, settings.value.relayName, client).library() }
            result.onSuccess { list ->
                runCatching { savedLibrary.writeText(json.encodeToString(LibraryList.serializer(), list)) }
                library.value = LibraryUi(list = list)
            }.onFailure {
                // The screen says the list is the last one saved.
                library.update { it.copy(loading = false, stale = true) }
            }
        }
    }

    /** Keeps a video on this device, and starts downloading when nothing runs yet. */
    fun setPinned(id: String, keep: Boolean) {
        app.settings.update { if (keep) it.copy(pinned = it.pinned + id) else it.copy(pinned = it.pinned - id) }
        if (keep && sharing.value.mode == null) downloadNow()
    }

    fun downloadNow() {
        runCatching { Sharing.start(app, Mode.DOWNLOAD) }
    }

    // Play on TV

    fun chooseTv(video: LibraryVideo) {
        val relay = sharing.value.relay
        if (relay == null || sharing.value.mode != Mode.SHARE) {
            say(R.string.tv_needs_sharing)
            return
        }
        tvChoice.value = TvChoice(video)
        viewModelScope.launch(Dispatchers.IO) {
            relay.tv.finder.refresh()
            val devices = relay.tv.finder.devices(true)
            tvChoice.update { it?.copy(searching = false, devices = devices) }
        }
    }

    fun playOn(device: Device) {
        val choice = tvChoice.value ?: return
        val relay = sharing.value.relay ?: return
        tvChoice.update { it?.copy(searching = true, failure = null) }
        viewModelScope.launch(Dispatchers.IO) {
            try {
                val played = relay.tv.play(device, choice.video.id, true)
                val media = played.media
                tvChoice.value = null
                when {
                    played.startsInMs > 0 -> say(R.string.tv_starts_in, media.title, device.name, ceil(played.startsInMs / 60_000.0).toInt())
                    media.note.isEmpty() -> say(R.string.tv_playing, media.title, device.name)
                    else -> say(R.string.tv_playing_note, media.title, device.name, media.note)
                }
            } catch (e: Exception) {
                tvChoice.update { it?.copy(searching = false, failure = TvApi.explain(device, e).second) }
            }
        }
    }

    fun closeTvChoice() {
        tvChoice.value = null
    }

    override fun onCleared() {
        client.close()
    }
}
