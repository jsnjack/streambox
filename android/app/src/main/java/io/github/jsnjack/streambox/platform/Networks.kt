package io.github.jsnjack.streambox.platform

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import io.github.jsnjack.streambox.core.SharedNetwork
import io.github.jsnjack.streambox.core.neighbours
import kotlinx.coroutines.channels.awaitClose
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.callbackFlow
import kotlinx.coroutines.flow.conflate
import java.net.Inet4Address
import java.net.InetAddress
import java.net.NetworkInterface

/** The Wi-Fi (or Ethernet) network a relay can share with. */
data class LocalNetwork(
    val network: Network,
    val interfaceName: String,
    val address: Inet4Address,
    val prefixLength: Int,
    val gateway: String,
) {
    val shared: SharedNetwork? get() = NetworkInterface.getByName(interfaceName)?.let { SharedNetwork(it, address, prefixLength) }
    /** The other addresses on this network, for a search that asks each directly. */
    val neighbours: List<InetAddress> get() = neighbours(address, prefixLength)
    val cidr: String get() = cidrOf(address, prefixLength)

    /** Whether [other] is the same Wi-Fi with the same address: sharing goes on. */
    fun sameAs(other: LocalNetwork?) = other != null && other.interfaceName == interfaceName && other.address == address &&
        other.prefixLength == prefixLength
    val identity: AutoShareNetwork get() = AutoShareNetwork(cidrOf(address, prefixLength), gateway)
}

/** The networks that matter to the relay right now. */
data class NetworkSnapshot(val local: LocalNetwork?, val vpn: Boolean)

fun cidrOf(address: Inet4Address, prefixLength: Int): String {
    val bits = address.address.fold(0) { acc, b -> (acc shl 8) or (b.toInt() and 0xff) }
    val mask = if (prefixLength == 0) 0 else -1 shl (32 - prefixLength)
    val network = bits and mask
    return "${network ushr 24 and 0xff}.${network ushr 16 and 0xff}.${network ushr 8 and 0xff}.${network and 0xff}/$prefixLength"
}

/** Reads the Wi-Fi and VPN state from ConnectivityManager. */
class Networks(context: Context) {
    private val connectivity = context.getSystemService(ConnectivityManager::class.java)

    @Suppress("DEPRECATION") // allNetworks: the callback API gives one network at a time, and this needs them all at once.
    fun snapshot(): NetworkSnapshot {
        var local: LocalNetwork? = null
        var vpn = false
        for (network in connectivity.allNetworks) {
            val capabilities = connectivity.getNetworkCapabilities(network) ?: continue
            if (capabilities.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) {
                vpn = true
                continue
            }
            val lan = capabilities.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) || capabilities.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET)
            if (!lan || local != null) continue
            local = describe(network, connectivity.getLinkProperties(network) ?: continue)
        }
        return NetworkSnapshot(local, vpn)
    }

    private fun describe(network: Network, link: LinkProperties): LocalNetwork? {
        val name = link.interfaceName ?: return null
        val address = link.linkAddresses.firstOrNull { it.address is Inet4Address && it.prefixLength < 32 } ?: return null
        val gateway = link.routes.firstOrNull { it.isDefaultRoute && it.gateway is Inet4Address }?.gateway?.hostAddress.orEmpty()
        return LocalNetwork(network, name, address.address as Inet4Address, address.prefixLength, gateway)
    }

    /** Emits whenever a network appears, changes or goes away. */
    fun changes(): Flow<Unit> = callbackFlow {
        val callback = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) { trySend(Unit) }
            override fun onLost(network: Network) { trySend(Unit) }
            override fun onLinkPropertiesChanged(network: Network, linkProperties: LinkProperties) { trySend(Unit) }
            override fun onCapabilitiesChanged(network: Network, networkCapabilities: NetworkCapabilities) { trySend(Unit) }
        }
        val request = NetworkRequest.Builder()
            .removeCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
            .build()
        connectivity.registerNetworkCallback(request, callback)
        trySend(Unit)
        awaitClose { connectivity.unregisterNetworkCallback(callback) }
    }.conflate()

    companion object {
        /** Whether [server]'s address lies in [local]: then the VPN cannot reach it, or this is home. */
        fun clash(local: LocalNetwork, server: InetAddress?): Boolean =
            server is Inet4Address && cidrOf(server, local.prefixLength) == cidrOf(local.address, local.prefixLength)
    }
}
