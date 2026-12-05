package io.github.jsnjack.streambox.ui

import android.os.Build
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.dynamicDarkColorScheme
import androidx.compose.material3.dynamicLightColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext

private val Light = lightColorScheme(primary = Color(0xFF1F6FD1), secondary = Color(0xFF52607A))
private val Dark = darkColorScheme(primary = Color(0xFF9FC4FF), secondary = Color(0xFFBAC7E3))

/** Material 3 with the wallpaper's colours where Android offers them (12 and later). */
@Composable
fun StreamBoxTheme(content: @Composable () -> Unit) {
    val dark = isSystemInDarkTheme()
    val context = LocalContext.current
    val colors = when {
        Build.VERSION.SDK_INT >= Build.VERSION_CODES.S -> if (dark) dynamicDarkColorScheme(context) else dynamicLightColorScheme(context)
        dark -> Dark
        else -> Light
    }
    MaterialTheme(colorScheme = colors, content = content)
}

/** Colours for the check marks: good, warning, bad. */
object CheckColors {
    val good = Color(0xFF1E9E5A)
    val warn = Color(0xFFE0A000)
    val bad = Color(0xFFE5383B)
}
