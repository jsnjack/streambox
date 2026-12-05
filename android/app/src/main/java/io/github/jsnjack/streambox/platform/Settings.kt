package io.github.jsnjack.streambox.platform

import android.content.Context
import android.os.Build
import androidx.core.content.edit
import io.github.jsnjack.streambox.core.Pairing
import io.github.jsnjack.streambox.core.json
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.serialization.Serializable
import kotlinx.serialization.builtins.SetSerializer
import kotlinx.serialization.builtins.serializer

/** A Wi-Fi network to share with automatically, recognised by its address and gateway. */
@Serializable
data class AutoShareNetwork(val network: String, val gateway: String)

/** What the app remembers: the pairing, its name on the TVs, auto-share and Take with you. */
data class AppSettings(
    val pairing: Pairing? = null,
    val relayName: String = "",
    val autoShare: Set<AutoShareNetwork> = emptySet(),
    val pinned: Set<String> = emptySet(),
    val cacheGigabytes: Int = 16,
)

/**
 * Stores [AppSettings] in private SharedPreferences. The pairing token lets
 * anyone who has it browse the server, so it stays in app-private storage
 * and out of backups (data_extraction_rules.xml).
 */
class Settings(context: Context) {
    private val preferences = context.getSharedPreferences("streambox", Context.MODE_PRIVATE)
    private val state = MutableStateFlow(read())
    val flow: StateFlow<AppSettings> = state
    val value: AppSettings get() = state.value

    private fun read() = AppSettings(
        pairing = preferences.getString(PAIRING, null)?.let { runCatching { json.decodeFromString(Pairing.serializer(), it) }.getOrNull() },
        relayName = preferences.getString(NAME, null) ?: defaultName(),
        autoShare = preferences.getString(AUTO_SHARE, null)
            ?.let { runCatching { json.decodeFromString(SetSerializer(AutoShareNetwork.serializer()), it) }.getOrNull() }
            .orEmpty(),
        pinned = preferences.getString(PINNED, null)
            ?.let { runCatching { json.decodeFromString(SetSerializer(String.serializer()), it) }.getOrNull() }
            .orEmpty(),
        cacheGigabytes = preferences.getInt(CACHE_GB, 16),
    )

    fun update(change: (AppSettings) -> AppSettings) = synchronized(this) {
        val next = change(state.value)
        preferences.edit {
            putString(PAIRING, next.pairing?.let { json.encodeToString(Pairing.serializer(), it) })
            putString(NAME, next.relayName)
            putString(AUTO_SHARE, json.encodeToString(SetSerializer(AutoShareNetwork.serializer()), next.autoShare))
            putString(PINNED, json.encodeToString(SetSerializer(String.serializer()), next.pinned))
            putInt(CACHE_GB, next.cacheGigabytes)
        }
        state.value = next
    }

    private companion object {
        const val PAIRING = "pairing"
        const val NAME = "relay_name"
        const val AUTO_SHARE = "auto_share"
        const val PINNED = "pinned"
        const val CACHE_GB = "cache_gb"

        fun defaultName(): String = Build.MODEL.trim().ifEmpty { "Android" }
    }
}
