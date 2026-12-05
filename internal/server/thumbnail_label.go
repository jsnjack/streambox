package server

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"strings"
)

const (
	labelGlyphWidth  = 5
	labelGlyphHeight = 7
	labelMaxScale    = 2 // 14-pixel-high text: legible on a 160-pixel thumbnail.
	checkMaxScale    = 3 // The watched mark is one glyph and can be larger.
	labelMargin      = 4
	labelQuality     = 90
)

// labelGlyphs is a 5×7 bitmap font holding only the runes media.EpisodeCode
// produces. A built-in font avoids depending on FFmpeg's drawtext filter or
// on fonts installed on the server.
var labelGlyphs = map[rune][labelGlyphHeight]string{
	'0': {".###.", "#...#", "#...#", "#...#", "#...#", "#...#", ".###."},
	'1': {"..#..", ".##..", "..#..", "..#..", "..#..", "..#..", ".###."},
	'2': {".###.", "#...#", "....#", "...#.", "..#..", ".#...", "#####"},
	'3': {"#####", "...#.", "..#..", "...#.", "....#", "#...#", ".###."},
	'4': {"...#.", "..##.", ".#.#.", "#..#.", "#####", "...#.", "...#."},
	'5': {"#####", "#....", "####.", "....#", "....#", "#...#", ".###."},
	'6': {"..##.", ".#...", "#....", "####.", "#...#", "#...#", ".###."},
	'7': {"#####", "....#", "...#.", "..#..", ".#...", ".#...", ".#..."},
	'8': {".###.", "#...#", "#...#", ".###.", "#...#", "#...#", ".###."},
	'9': {".###.", "#...#", "#...#", ".####", "....#", "...#.", ".##.."},
	'E': {"#####", "#....", "#....", "####.", "#....", "#....", "#####"},
	'S': {".####", "#....", "#....", ".###.", "....#", "....#", "####."},
}

// checkGlyph is the watched mark: a tick two pixels thick.
var checkGlyph = []string{
	"......#",
	".....##",
	"#...##.",
	"##.##..",
	".###...",
	"..#....",
}

var (
	labelBackground = image.NewUniform(color.NRGBA{A: 176})
	labelForeground = image.NewUniform(color.White)
	checkBackground = image.NewUniform(color.NRGBA{R: 30, G: 150, B: 60, A: 235})
	watchedShade    = image.NewUniform(color.NRGBA{A: 110})
)

// TV menus show thumbnails in square tiles. LG webOS crops a 16:9 frame to
// its centre square, draws a play icon over the top-right quarter of the
// tile and the title over its bottom fifth. Badges therefore stay inside
// the centre square: the episode code at its top left, ending before the
// play icon, and the watched mark at its right edge, between the play icon
// and the title. The limits are percentages of the square's side.
const (
	playIconLeft   = 70 // the episode code ends left of this
	playIconBottom = 25 // the watched mark starts below this
	titleTop       = 75 // both badges end above this
)

// badgeThumbnail draws an item's badges on a JPEG thumbnail and keeps its
// dimensions: the episode code (such as "S01E02") on two lines in a dark
// badge, and for a file watched to the end a darker frame with a green
// tick. A badge that does not fit is left out. With nothing to draw it
// returns the thumbnail as is.
func badgeThumbnail(data []byte, episode string, watched bool) ([]byte, error) {
	if episode == "" && !watched {
		return data, nil
	}
	lines := episodeLines(episode)
	for _, line := range lines {
		for _, r := range line {
			if _, ok := labelGlyphs[r]; !ok {
				return nil, fmt.Errorf("label thumbnail: no glyph for %q", r)
			}
		}
	}
	frame, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode thumbnail for badges: %w", err)
	}
	bounds := frame.Bounds()
	canvas := image.NewRGBA(bounds)
	draw.Draw(canvas, bounds, frame, bounds.Min, draw.Src)
	safe := centreSquare(bounds)
	at := func(percentX, percentY int) image.Point {
		return safe.Min.Add(image.Pt(safe.Dx()*percentX/100, safe.Dy()*percentY/100))
	}
	if watched {
		draw.Draw(canvas, bounds, watchedShade, image.Point{}, draw.Over)
	}
	var episodeBadge image.Rectangle
	if len(lines) > 0 {
		corner := safe.Min.Add(image.Pt(labelMargin, labelMargin))
		area := image.Rectangle{Min: corner, Max: at(playIconLeft, titleTop)}
		scale, badge := placeBadge(textSize(lines), labelMaxScale, func(size image.Point) image.Rectangle {
			return image.Rectangle{Min: corner, Max: corner.Add(size)}
		}, func(badge image.Rectangle) bool { return badge.In(area) })
		if scale > 0 {
			episodeBadge = badge
			draw.Draw(canvas, badge, labelBackground, image.Point{}, draw.Over)
			for i, line := range lines {
				left := badge.Min.Add(image.Pt(2*scale, 2*scale+i*(labelGlyphHeight+1)*scale))
				for j, r := range line {
					glyph := labelGlyphs[r]
					drawGlyph(canvas, glyph[:], left.Add(image.Pt(j*(labelGlyphWidth+1)*scale, 0)), scale)
				}
			}
		}
	}
	if watched {
		area := image.Rectangle{Min: at(0, playIconBottom), Max: at(100, titleTop)}.Inset(labelMargin)
		gap := episodeBadge.Inset(-labelMargin)
		content := image.Pt(len(checkGlyph[0]), len(checkGlyph))
		scale, badge := placeBadge(content, checkMaxScale, func(size image.Point) image.Rectangle {
			corner := image.Pt(safe.Max.X-labelMargin-size.X, safe.Min.Y+(safe.Dy()-size.Y)/2)
			return image.Rectangle{Min: corner, Max: corner.Add(size)}
		}, func(badge image.Rectangle) bool { return badge.In(area) && !badge.Overlaps(gap) })
		if scale > 0 {
			draw.Draw(canvas, badge, checkBackground, image.Point{}, draw.Over)
			drawGlyph(canvas, checkGlyph, badge.Min.Add(image.Pt(2*scale, 2*scale)), scale)
		}
	}
	var output bytes.Buffer
	if err := jpeg.Encode(&output, canvas, &jpeg.Options{Quality: labelQuality}); err != nil {
		return nil, fmt.Errorf("encode thumbnail with badges: %w", err)
	}
	return output.Bytes(), nil
}

// episodeLines splits an episode code before the episode number, "S01E02"
// into "S01" and "E02", so the badge is narrow enough for a square tile.
func episodeLines(episode string) []string {
	if episode == "" {
		return nil
	}
	if i := strings.IndexByte(episode, 'E'); i > 0 {
		return []string{episode[:i], episode[i:]}
	}
	return []string{episode}
}

// centreSquare returns the largest square centred in bounds.
func centreSquare(bounds image.Rectangle) image.Rectangle {
	side := min(bounds.Dx(), bounds.Dy())
	corner := bounds.Min.Add(image.Pt((bounds.Dx()-side)/2, (bounds.Dy()-side)/2))
	return image.Rectangle{Min: corner, Max: corner.Add(image.Pt(side, side))}
}

// textSize returns the unscaled size of lines of label glyphs, with one
// pixel between glyphs and between lines.
func textSize(lines []string) image.Point {
	width := 0
	for _, line := range lines {
		width = max(width, len(line)*(labelGlyphWidth+1)-1)
	}
	return image.Pt(width, len(lines)*(labelGlyphHeight+1)-1)
}

// placeBadge returns the largest scale up to maxScale at which a badge
// for content, plus a padding of two scaled pixels on every side, placed
// by place, is accepted by fits, and the badge at that scale. It returns
// a scale of 0 when no scale fits.
func placeBadge(content image.Point, maxScale int, place func(size image.Point) image.Rectangle, fits func(image.Rectangle) bool) (int, image.Rectangle) {
	for scale := maxScale; scale > 0; scale-- {
		badge := place(content.Add(image.Pt(4, 4)).Mul(scale))
		if fits(badge) {
			return scale, badge
		}
	}
	return 0, image.Rectangle{}
}

// drawGlyph draws the '#' pixels of a bitmap glyph in white, each as a
// scale×scale square, with the glyph's top-left corner at origin.
func drawGlyph(canvas *image.RGBA, rows []string, origin image.Point, scale int) {
	for y, row := range rows {
		for x, pixel := range row {
			if pixel != '#' {
				continue
			}
			dot := image.Rect(0, 0, scale, scale).Add(origin.Add(image.Pt(x*scale, y*scale)))
			draw.Draw(canvas, dot, labelForeground, image.Point{}, draw.Src)
		}
	}
}
