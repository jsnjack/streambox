package io.github.jsnjack.streambox.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.RowScope
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.ProvideTextStyle
import androidx.compose.material3.Switch
import androidx.compose.material3.SwitchColors
import androidx.compose.material3.SwitchDefaults
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalInspectionMode
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import io.github.jsnjack.streambox.R

// The parts every page is built from, in DeskLink's design: a big title
// with the state under it, flat white cards of rows, one blue main action.

/** The air above a page's big title. */
val TITLE_AIR = 48.dp

/** The widest a column of cards grows. */
val COLUMN_MAX_WIDTH = 760.dp

/** A row on a card is at least this tall. */
val ROW_HEIGHT = 64.dp

/** A button is at least this tall: Material's touch target, so that a filled and an outlined one match. */
private val BUTTON_HEIGHT = 48.dp

/** How faint a disabled row's text is, as Material's disabled content. */
private const val DISABLED_ALPHA = 0.38f

/** The main action's gradient, top to bottom. */
private val ActionGradient = Brush.verticalGradient(listOf(Color(0xFF3B79C9), Color(0xFF306EC0)))

private val ButtonPadding = PaddingValues(horizontal = 20.dp, vertical = 8.dp)

/** An empty height in the 4-point grid, for the space between groups. */
@Composable
fun Gap(height: Dp = 12.dp) = Spacer(Modifier.height(height))

/** A page's big title, with [state] under it in muted text. */
@Composable
fun PageTitle(title: String, state: String?, modifier: Modifier = Modifier) {
    Column(modifier, verticalArrangement = Arrangement.spacedBy(4.dp)) {
        Text(
            title, style = MaterialTheme.typography.displaySmall, maxLines = 2, overflow = TextOverflow.Ellipsis,
            modifier = Modifier.semantics { heading() },
        )
        state?.let { Text(it, style = MaterialTheme.typography.bodyMedium, color = AppTheme.colors.muted) }
    }
}

/** "‹ StreamBox": the way back from a page, as a link above its title. */
@Composable
fun BackLink(label: String, onBack: () -> Unit, modifier: Modifier = Modifier) {
    LinkButton(onBack, modifier) {
        Icon(painterResource(R.drawable.ic_arrow_back), contentDescription = null, modifier = Modifier.size(18.dp))
        Spacer(Modifier.width(4.dp))
        Text(label)
    }
}

/** Rows that belong together on one card, with a 1 dp line between them; null rows are left out. */
@Composable
fun CardGroup(rows: List<(@Composable () -> Unit)?>, modifier: Modifier = Modifier) {
    val shown = rows.filterNotNull()
    if (shown.isEmpty()) return
    Column(modifier.fillMaxWidth().clip(CardShape).background(AppTheme.colors.card)) {
        shown.forEachIndexed { i, row ->
            if (i > 0) RowLine()
            row()
        }
    }
}

/** The line between two rows of a card. */
@Composable
fun RowLine() = HorizontalDivider(Modifier.padding(horizontal = 16.dp), thickness = 1.dp, color = AppTheme.colors.line)

/** A group's name above its card. */
@Composable
fun GroupName(text: String, modifier: Modifier = Modifier) {
    Text(
        text, style = MaterialTheme.typography.labelMedium, color = AppTheme.colors.link,
        modifier = modifier.padding(start = 16.dp, top = 20.dp, bottom = 6.dp).semantics { heading() },
    )
}

/** One row of a card: [title] with an optional line under it, something before it such as a [Dot], and its control on the right. */
@Composable
fun CardRow(
    title: String,
    subtitle: String?,
    modifier: Modifier = Modifier,
    enabled: Boolean = true,
    leading: (@Composable () -> Unit)? = null,
    trailing: (@Composable () -> Unit)? = null,
) {
    Row(
        modifier.fillMaxWidth().heightIn(min = ROW_HEIGHT).padding(horizontal = 16.dp, vertical = 10.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        leading?.let {
            it()
            Spacer(Modifier.width(14.dp))
        }
        Column(Modifier.weight(1f).alpha(if (enabled) 1f else DISABLED_ALPHA), verticalArrangement = Arrangement.spacedBy(2.dp)) {
            Text(title, style = MaterialTheme.typography.titleSmall)
            subtitle?.let { Text(it, style = MaterialTheme.typography.bodySmall, color = AppTheme.colors.muted) }
        }
        trailing?.let {
            Spacer(Modifier.width(16.dp))
            it()
        }
    }
}

/** A [CardRow] with a switch; a tap anywhere on the row flips it. */
@Composable
fun SwitchRow(title: String, subtitle: String?, checked: Boolean, onChange: (Boolean) -> Unit, enabled: Boolean = true) {
    CardRow(
        title, subtitle,
        Modifier.toggleable(value = checked, enabled = enabled, role = Role.Switch, onValueChange = onChange),
        enabled,
    ) { Switch(checked = checked, onCheckedChange = null, enabled = enabled, colors = switchColors()) }
}

/** GNOME's switch: a white knob on blue when on and on grey when off, without an outline. */
@Composable
private fun switchColors(): SwitchColors {
    val c = AppTheme.colors
    val off = if (c.dark) c.line else Color(0xFFD1D0CD)
    return SwitchDefaults.colors(
        checkedThumbColor = Color.White, checkedTrackColor = c.blueInk, checkedBorderColor = Color.Transparent,
        uncheckedThumbColor = if (c.dark) c.text else Color.White, uncheckedTrackColor = off, uncheckedBorderColor = Color.Transparent,
        disabledCheckedTrackColor = c.blueInk.copy(alpha = DISABLED_ALPHA), disabledCheckedThumbColor = Color.White.copy(alpha = 0.8f),
        disabledUncheckedTrackColor = off.copy(alpha = DISABLED_ALPHA), disabledUncheckedThumbColor = Color.White.copy(alpha = 0.8f),
        disabledUncheckedBorderColor = Color.Transparent, disabledCheckedBorderColor = Color.Transparent,
    )
}

/** A status dot: words always sit beside it, so colour never carries the meaning alone. */
@Composable
fun Dot(color: Color, size: Dp = 10.dp) {
    Box(Modifier.size(size).background(color, CircleShape))
}

/** Shows activity; previews and screenshots keep a single frame. */
@Composable
fun Busy(modifier: Modifier = Modifier) {
    val sized = modifier.size(20.dp)
    if (LocalInspectionMode.current) {
        CircularProgressIndicator(progress = { 0.7f }, modifier = sized, strokeWidth = 2.dp, color = AppTheme.colors.link)
    } else {
        CircularProgressIndicator(sized, strokeWidth = 2.dp, color = AppTheme.colors.link)
    }
}

/** An error where it happened: what failed in [title], and what to do in [body]. */
@Composable
fun ErrorBanner(title: String, body: String? = null, modifier: Modifier = Modifier) {
    val color = MaterialTheme.colorScheme.onErrorContainer
    Column(
        modifier.fillMaxWidth().clip(CardShape).background(MaterialTheme.colorScheme.errorContainer).padding(horizontal = 16.dp, vertical = 12.dp),
        verticalArrangement = Arrangement.spacedBy(4.dp),
    ) {
        Text(title, style = MaterialTheme.typography.labelLarge, color = color)
        body?.let { Text(it, style = MaterialTheme.typography.bodySmall, color = color) }
    }
}

/** A note that is not an error, on blue tint. */
@Composable
fun NoteBanner(text: String, modifier: Modifier = Modifier, action: (@Composable () -> Unit)? = null) {
    Column(modifier.fillMaxWidth().clip(CardShape).background(AppTheme.colors.blueTint).padding(horizontal = 16.dp, vertical = 12.dp)) {
        Text(text, style = MaterialTheme.typography.bodySmall, color = AppTheme.colors.text)
        action?.let {
            Gap(8.dp)
            it()
        }
    }
}

/** A page's main action: blue with white text. */
@Composable
fun PrimaryButton(onClick: () -> Unit, modifier: Modifier = Modifier, enabled: Boolean = true, content: @Composable RowScope.() -> Unit) {
    val c = AppTheme.colors
    Button(
        onClick = onClick, enabled = enabled, shape = CardShape,
        colors = ButtonDefaults.buttonColors(
            containerColor = Color.Transparent, contentColor = Color.White,
            disabledContainerColor = c.line, disabledContentColor = c.muted,
        ),
        contentPadding = ButtonPadding,
        modifier = (if (enabled) modifier.background(ActionGradient, CardShape) else modifier).heightIn(min = BUTTON_HEIGHT),
    ) { ProvideTextStyle(MaterialTheme.typography.labelLarge) { content() } }
}

/** A secondary action: a card with a 1 dp line and the text in the link colour. */
@Composable
fun QuietButton(onClick: () -> Unit, modifier: Modifier = Modifier, enabled: Boolean = true, content: @Composable RowScope.() -> Unit) {
    val c = AppTheme.colors
    OutlinedButton(
        onClick = onClick, enabled = enabled, shape = CardShape, border = BorderStroke(1.dp, c.line),
        colors = ButtonDefaults.outlinedButtonColors(containerColor = c.card, contentColor = c.link, disabledContentColor = c.muted),
        contentPadding = ButtonPadding,
        modifier = modifier.heightIn(min = BUTTON_HEIGHT),
    ) { ProvideTextStyle(MaterialTheme.typography.labelLarge) { content() } }
}

/** What loses something, in a dialog that names the consequence: red with white text. */
@Composable
fun DangerButton(onClick: () -> Unit, modifier: Modifier = Modifier, content: @Composable RowScope.() -> Unit) {
    Button(
        onClick = onClick, shape = CardShape,
        colors = ButtonDefaults.buttonColors(containerColor = AppTheme.colors.danger, contentColor = Color.White),
        contentPadding = ButtonPadding,
        modifier = modifier.heightIn(min = BUTTON_HEIGHT),
    ) { ProvideTextStyle(MaterialTheme.typography.labelLarge) { content() } }
}

/** A small action as a link, in [color] when it is not an ordinary one. */
@Composable
fun LinkButton(
    onClick: () -> Unit,
    modifier: Modifier = Modifier,
    enabled: Boolean = true,
    color: Color = AppTheme.colors.link,
    content: @Composable RowScope.() -> Unit,
) {
    TextButton(
        onClick = onClick, modifier = modifier, enabled = enabled, contentPadding = PaddingValues(horizontal = 12.dp),
        colors = ButtonDefaults.textButtonColors(contentColor = color, disabledContentColor = AppTheme.colors.muted),
    ) { ProvideTextStyle(MaterialTheme.typography.labelLarge) { content() } }
}
