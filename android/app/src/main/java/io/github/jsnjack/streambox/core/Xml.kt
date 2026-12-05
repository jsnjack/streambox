package io.github.jsnjack.streambox.core

/**
 * An XML element: its local name (namespace prefix dropped), text and
 * children. UPnP device descriptions and SOAP replies need nothing more.
 */
class XmlElement(val name: String) {
    val children = mutableListOf<XmlElement>()
    internal val textBuilder = StringBuilder()
    val text: String get() = textBuilder.toString().trim()

    fun child(name: String): XmlElement? = children.firstOrNull { it.name == name }

    /** The text of the child at [path], such as "device/friendlyName". */
    fun textAt(path: String): String {
        var element: XmlElement? = this
        for (part in path.split('/')) element = element?.child(part)
        return element?.text.orEmpty()
    }

    /** Every descendant called [name], depth first. */
    fun findAll(name: String): List<XmlElement> {
        val found = mutableListOf<XmlElement>()
        fun walk(element: XmlElement) {
            for (child in element.children) {
                if (child.name == name) found += child
                walk(child)
            }
        }
        walk(this)
        return found
    }

    fun find(name: String): XmlElement? = if (this.name == name) this else findAll(name).firstOrNull()
}

/**
 * Parses an XML document into elements. It skips the declaration,
 * comments, processing instructions and any DOCTYPE without expanding
 * entities, and decodes the five named entities and numeric references.
 */
object Xml {
    fun parse(xml: String): XmlElement {
        val root = XmlElement("#document")
        val stack = ArrayDeque<XmlElement>().apply { addLast(root) }
        var i = 0
        while (i < xml.length) {
            val lt = xml.indexOf('<', i)
            if (lt < 0) {
                stack.last().textBuilder.append(decode(xml.substring(i)))
                break
            }
            if (lt > i) stack.last().textBuilder.append(decode(xml.substring(i, lt)))
            when {
                xml.startsWith("<!--", lt) -> i = end(xml, "-->", lt)
                xml.startsWith("<![CDATA[", lt) -> {
                    val close = xml.indexOf("]]>", lt)
                    if (close < 0) throw IllegalArgumentException("unclosed CDATA")
                    stack.last().textBuilder.append(xml, lt + 9, close)
                    i = close + 3
                }
                xml.startsWith("<?", lt) -> i = end(xml, "?>", lt)
                xml.startsWith("<!", lt) -> i = skipDeclaration(xml, lt)
                xml.startsWith("</", lt) -> {
                    val close = xml.indexOf('>', lt)
                    if (close < 0) throw IllegalArgumentException("unclosed end tag")
                    val name = localName(xml.substring(lt + 2, close).trim())
                    while (stack.size > 1) {
                        if (stack.removeLast().name == name) break
                    }
                    i = close + 1
                }
                else -> {
                    val close = tagEnd(xml, lt)
                    val selfClosing = xml[close - 1] == '/'
                    val inner = xml.substring(lt + 1, if (selfClosing) close - 1 else close)
                    val name = localName(inner.takeWhile { !it.isWhitespace() })
                    val element = XmlElement(name)
                    stack.last().children += element
                    if (!selfClosing) stack.addLast(element)
                    i = close + 1
                }
            }
        }
        return root
    }

    private fun end(xml: String, marker: String, from: Int): Int {
        val close = xml.indexOf(marker, from)
        if (close < 0) throw IllegalArgumentException("unclosed $marker")
        return close + marker.length
    }

    /** Skips <!DOCTYPE …> including an internal subset in brackets. */
    private fun skipDeclaration(xml: String, from: Int): Int {
        var depth = 0
        for (j in from until xml.length) {
            when (xml[j]) {
                '[' -> depth++
                ']' -> depth--
                '>' -> if (depth <= 0) return j + 1
            }
        }
        throw IllegalArgumentException("unclosed declaration")
    }

    /** Finds the '>' closing a start tag, skipping quoted attribute values. */
    private fun tagEnd(xml: String, from: Int): Int {
        var quote = 0.toChar()
        for (j in from + 1 until xml.length) {
            val c = xml[j]
            if (quote != 0.toChar()) {
                if (c == quote) quote = 0.toChar()
            } else if (c == '"' || c == '\'') {
                quote = c
            } else if (c == '>') {
                return j
            }
        }
        throw IllegalArgumentException("unclosed start tag")
    }

    private fun localName(name: String) = name.substringAfter(':')

    fun decode(text: String): String {
        if ('&' !in text) return text
        val out = StringBuilder(text.length)
        var i = 0
        while (i < text.length) {
            val c = text[i]
            val semi = if (c == '&') text.indexOf(';', i) else -1
            if (semi < 0 || semi - i > 10) {
                out.append(c)
                i++
                continue
            }
            val entity = text.substring(i + 1, semi)
            val decoded = when {
                entity == "amp" -> "&"
                entity == "lt" -> "<"
                entity == "gt" -> ">"
                entity == "quot" -> "\""
                entity == "apos" -> "'"
                entity.startsWith("#x") -> entity.substring(2).toIntOrNull(16)?.let { String(Character.toChars(it)) }
                entity.startsWith("#") -> entity.substring(1).toIntOrNull()?.let { String(Character.toChars(it)) }
                else -> null
            }
            if (decoded == null) {
                out.append(c)
                i++
            } else {
                out.append(decoded)
                i = semi + 1
            }
        }
        return out.toString()
    }

    /**
     * Escapes text with the five named entities only: Samsung TVs reject
     * numeric character references.
     */
    fun escape(text: String): String {
        val out = StringBuilder(text.length + 16)
        for (c in text) {
            when (c) {
                '&' -> out.append("&amp;")
                '<' -> out.append("&lt;")
                '>' -> out.append("&gt;")
                '"' -> out.append("&quot;")
                '\'' -> out.append("&apos;")
                else -> out.append(c)
            }
        }
        return out.toString()
    }
}
