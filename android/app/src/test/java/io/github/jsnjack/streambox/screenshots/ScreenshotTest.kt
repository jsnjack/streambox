package io.github.jsnjack.streambox.screenshots

import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.material3.Surface
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalInspectionMode
import com.github.takahirom.roborazzi.captureRoboImage
import io.github.jsnjack.streambox.core.Device
import io.github.jsnjack.streambox.core.FoundServer
import io.github.jsnjack.streambox.core.HelloTv
import io.github.jsnjack.streambox.core.LibraryList
import io.github.jsnjack.streambox.core.LibraryVideo
import io.github.jsnjack.streambox.core.Pairing
import io.github.jsnjack.streambox.core.RelayStatus
import io.github.jsnjack.streambox.platform.AppSettings
import io.github.jsnjack.streambox.platform.AutoShareNetwork
import io.github.jsnjack.streambox.platform.Mode
import io.github.jsnjack.streambox.ui.LibraryUi
import io.github.jsnjack.streambox.ui.PairActions
import io.github.jsnjack.streambox.ui.PairPage
import io.github.jsnjack.streambox.ui.PairUi
import io.github.jsnjack.streambox.ui.SearchProblem
import io.github.jsnjack.streambox.ui.ServerCheck
import io.github.jsnjack.streambox.ui.ShareActions
import io.github.jsnjack.streambox.ui.SharePage
import io.github.jsnjack.streambox.ui.ShareUi
import io.github.jsnjack.streambox.ui.StreamBoxTheme
import io.github.jsnjack.streambox.ui.Tab
import io.github.jsnjack.streambox.ui.TabBar
import io.github.jsnjack.streambox.ui.TabRail
import io.github.jsnjack.streambox.ui.TakeActions
import io.github.jsnjack.streambox.ui.TakePage
import io.github.jsnjack.streambox.ui.TakeUi
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.annotation.Config
import org.robolectric.annotation.GraphicsMode
import java.io.File

/**
 * Renders the pages with made-up state, at the sizes of a Galaxy Tab S9 and
 * a phone, into the directory `make screenshots` names. They are for looking
 * at: nothing compares them.
 */
@RunWith(RobolectricTestRunner::class)
@GraphicsMode(GraphicsMode.Mode.NATIVE)
// Compose's test rule needs an Espresso that does not run on SDK 37 yet.
@Config(sdk = [35])
class ScreenshotTest {
    @Test
    @Config(qualifiers = LANDSCAPE_LIGHT)
    fun pairFoundLandscapeLight() = capture("pair-found-landscape-light") { PairPage(form, false, NoPairActions) }

    @Test
    @Config(qualifiers = PORTRAIT_DARK)
    fun pairSearchingPortraitDark() = capture("pair-searching-portrait-dark") {
        PairPage(form.copy(found = emptyList(), searching = true, searched = false), true, NoPairActions)
    }

    @Test
    @Config(qualifiers = PHONE_LIGHT)
    fun pairNonePhoneLight() = capture("pair-none-phone-light") {
        PairPage(form.copy(found = emptyList(), error = "The server did not answer."), false, NoPairActions)
    }

    @Test
    @Config(qualifiers = PHONE_DARK)
    fun pairNoWifiPhoneDark() = capture("pair-no-wifi-phone-dark") {
        PairPage(form.copy(found = emptyList(), problem = SearchProblem.NO_WIFI), false, NoPairActions)
    }

    @Test
    @Config(qualifiers = LANDSCAPE_LIGHT)
    fun shareLandscapeLight() = capture("share-landscape-light") { WithTabs(Tab.SHARE) { SharePage(sharing, NoShareActions) } }

    @Test
    @Config(qualifiers = LANDSCAPE_DARK)
    fun shareLandscapeDark() = capture("share-landscape-dark") { WithTabs(Tab.SHARE) { SharePage(sharing, NoShareActions) } }

    @Test
    @Config(qualifiers = PORTRAIT_LIGHT)
    fun shareHomePortraitLight() = capture("share-home-portrait-light") {
        WithTabs(Tab.SHARE) { SharePage(ShareUi(settings, server, wifi = wifi, home = true), NoShareActions) }
    }

    @Test
    @Config(qualifiers = PHONE_DARK)
    fun shareNoVpnPhoneDark() = capture("share-no-vpn-phone-dark") {
        WithTabs(Tab.SHARE) {
            SharePage(ShareUi(settings, ServerCheck(ServerCheck.State.DOWN), wifi = wifi, runsInBackground = false), NoShareActions)
        }
    }

    @Test
    @Config(qualifiers = LANDSCAPE_LIGHT)
    fun takeLandscapeLight() = capture("take-landscape-light") { WithTabs(Tab.TAKE) { TakePage(take, NoTakeActions) } }

    @Test
    @Config(qualifiers = PHONE_DARK)
    fun takePhoneDark() = capture("take-phone-dark") {
        WithTabs(Tab.TAKE) { TakePage(take.copy(mode = null, library = take.library.copy(stale = true)), NoTakeActions) }
    }

    private fun capture(name: String, content: @Composable () -> Unit) {
        val dir = System.getProperty("streambox.screenshots") ?: error("run through make screenshots")
        captureRoboImage(File(dir, "$name.png").path) {
            CompositionLocalProvider(LocalInspectionMode provides true) {
                StreamBoxTheme { Surface(Modifier.fillMaxSize()) { content() } }
            }
        }
    }

    /** The page with its tabs, placed as StreamBoxApp places them. */
    @Composable
    private fun WithTabs(tab: Tab, page: @Composable () -> Unit) = BoxWithConstraints {
        if (maxWidth > maxHeight) {
            Row {
                TabRail(tab) {}
                Box(Modifier.weight(1f)) { page() }
            }
        } else {
            Column {
                Box(Modifier.weight(1f)) { page() }
                TabBar(tab) {}
            }
        }
    }

    private val form = PairUi(
        visible = true, name = "Tab S9", found = listOf(FoundServer("StreamBox", "http://192.168.1.10:8080")), searched = true, network = "192.168.1.0/24",
    )
    private val wifi = AutoShareNetwork("192.168.50.0/24", "192.168.50.1")
    private val settings = AppSettings(
        pairing = Pairing(server = "http://10.8.0.1:8080", id = "a", token = "t", name = "StreamBox"), relayName = "Tab S9",
        autoShare = setOf(wifi, AutoShareNetwork("192.168.0.0/24", "192.168.0.1")), pinned = setOf("1", "2"),
    )
    private val server = ServerCheck(ServerCheck.State.OK, "StreamBox", 24.0)
    private val status = RelayStatus(
        running = true, serverReachable = true, serverName = "StreamBox", announcedName = "StreamBox (via Tab S9)", address = "192.168.50.20:8080",
        network = wifi.network, speed = 24e6, cached = 5_368_709_120, ready = 3, readyIds = setOf("1"), progress = mapOf("2" to 0.4f),
        tvs = listOf(
            HelloTv(name = "Samsung QE55", address = "192.168.50.31", playing = "The Long Voyage"),
            HelloTv(name = "LG TV", address = "192.168.50.32"),
        ),
        events = listOf("20:01 Sharing on 192.168.50.0/24", "20:03 Samsung QE55 connected", "20:04 Samsung QE55 plays The Long Voyage"),
    )
    private val sharing = ShareUi(settings, server, Mode.SHARE, status = status, wifi = wifi, vpn = true)
    private val take = TakeUi(
        LibraryUi(
            list = LibraryList(
                "StreamBox",
                listOf(
                    LibraryVideo("1", "The Long Voyage", size = 4_831_838_208, duration = 7200.0),
                    LibraryVideo("2", "A Quiet Harbour", size = 9_126_805_504, duration = 6900.0),
                    LibraryVideo("3", "Night Train", size = 1_932_735_283, duration = 5400.0, watched = true),
                    LibraryVideo("4", "The Lighthouse Keepers", folder = "The Lighthouse", episode = "S01E01", size = 1_288_490_188, duration = 3000.0),
                    LibraryVideo("5", "Fog", folder = "The Lighthouse", episode = "S01E02", size = 1_181_116_006, duration = 3000.0),
                ),
            ),
        ),
        pinned = settings.pinned, mode = Mode.SHARE, status = status,
    )

    private object NoPairActions : PairActions {
        override fun search() = Unit
        override fun pairWith(server: FoundServer) = Unit
        override fun pair() = Unit
        override fun edit(change: (PairUi) -> PairUi) = Unit
        override fun close() = Unit
    }

    private object NoShareActions : ShareActions {
        override fun share() = Unit
        override fun stop() = Unit
        override fun setAutoShare(on: Boolean) = Unit
        override fun forgetAutoShare(network: AutoShareNetwork) = Unit
        override fun allowBackground() = Unit
        override fun setRelayName(name: String) = Unit
        override fun setCacheGigabytes(gigabytes: Int) = Unit
        override fun pairAgain() = Unit
        override fun unpair() = Unit
    }

    private object NoTakeActions : TakeActions {
        override fun refresh() = Unit
        override fun downloadNow() = Unit
        override fun keep(video: LibraryVideo, keep: Boolean) = Unit
        override fun chooseTv(video: LibraryVideo) = Unit
        override fun playOn(device: Device) = Unit
        override fun closeTvChoice() = Unit
    }

    private companion object {
        // The Galaxy Tab S9 is 2560×1600 pixels at 340 dpi.
        const val LANDSCAPE_LIGHT = "w1205dp-h753dp-land-notnight-340dpi"
        const val LANDSCAPE_DARK = "w1205dp-h753dp-land-night-340dpi"
        const val PORTRAIT_LIGHT = "w753dp-h1205dp-port-notnight-340dpi"
        const val PORTRAIT_DARK = "w753dp-h1205dp-port-night-340dpi"
        const val PHONE_LIGHT = "w411dp-h915dp-port-notnight-420dpi"
        const val PHONE_DARK = "w411dp-h915dp-port-night-420dpi"
    }
}
