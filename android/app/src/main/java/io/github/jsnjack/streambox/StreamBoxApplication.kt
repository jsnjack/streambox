package io.github.jsnjack.streambox

import android.app.Application
import io.github.jsnjack.streambox.core.Log
import io.github.jsnjack.streambox.platform.Notifications
import io.github.jsnjack.streambox.platform.Settings

/** Logcat tag for everything the app and its relay log: `adb logcat -s StreamBox`. */
const val LOG_TAG = "StreamBox"

class StreamBoxApplication : Application() {
    lateinit var settings: Settings
        private set

    override fun onCreate() {
        super.onCreate()
        settings = Settings(this)
        // The relay core logs through this sink. It never logs the pairing token.
        Log.sink = { level, message ->
            when (level) {
                Log.Level.DEBUG -> android.util.Log.d(LOG_TAG, message)
                Log.Level.INFO -> android.util.Log.i(LOG_TAG, message)
                Log.Level.WARN -> android.util.Log.w(LOG_TAG, message)
            }
        }
        Notifications.createChannels(this)
    }
}

val android.content.Context.app: StreamBoxApplication get() = applicationContext as StreamBoxApplication
