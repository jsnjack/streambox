package server

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"strings"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

const (
	labelMaxTextHeight = 14 // capital height in pixels: legible on a 160-pixel thumbnail
	labelMinTextHeight = 7
	checkMaxSize       = 30 // diameter of the watched mark's disc
	checkMinSize       = 12
	labelMargin        = 4
	labelQuality       = 90
)

// labelFont is Go Bold, which golang.org/x/image ships as Go source, so the
// badges need neither FFmpeg's drawtext filter nor fonts on the server.
var labelFont = sync.OnceValues(func() (*opentype.Font, error) {
	return opentype.Parse(gobold.TTF)
})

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
// rounded badge, and for a file watched to the end a darker frame with a
// white tick on a green disc. Text and shapes are anti-aliased. A badge
// that does not fit is left out. With nothing to draw it returns the
// thumbnail as is.
func badgeThumbnail(data []byte, episode string, watched bool) ([]byte, error) {
	if episode == "" && !watched {
		return data, nil
	}
	lines := episodeLines(episode)
	var text *labelText
	if len(lines) > 0 {
		var err error
		if text, err = newLabelText(lines); err != nil {
			return nil, err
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
	if text != nil {
		corner := safe.Min.Add(image.Pt(labelMargin, labelMargin))
		area := image.Rectangle{Min: corner, Max: at(playIconLeft, titleTop)}
		height, badge := largestFit(labelMaxTextHeight, labelMinTextHeight, func(height int) image.Rectangle {
			return image.Rectangle{Min: corner, Max: corner.Add(text.badgeSize(height))}
		}, func(badge image.Rectangle) bool { return badge.In(area) })
		if height > 0 {
			episodeBadge = badge
			text.draw(canvas, badge, height)
		}
	}
	if watched {
		area := image.Rectangle{Min: at(0, playIconBottom), Max: at(100, titleTop)}.Inset(labelMargin)
		gap := episodeBadge.Inset(-labelMargin)
		size, badge := largestFit(checkMaxSize, checkMinSize, func(size int) image.Rectangle {
			corner := image.Pt(safe.Max.X-labelMargin-size, safe.Min.Y+(safe.Dy()-size)/2)
			return image.Rectangle{Min: corner, Max: corner.Add(image.Pt(size, size))}
		}, func(badge image.Rectangle) bool { return badge.In(area) && !badge.Overlaps(gap) })
		if size > 0 {
			drawCheck(canvas, badge)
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

// largestFit returns the largest size from maxSize down to minSize whose
// badge, placed by place, is accepted by fits, and that badge. It returns
// a size of 0 when none fits.
func largestFit(maxSize, minSize int, place func(size int) image.Rectangle, fits func(image.Rectangle) bool) (int, image.Rectangle) {
	for size := maxSize; size >= minSize; size-- {
		if badge := place(size); fits(badge) {
			return size, badge
		}
	}
	return 0, image.Rectangle{}
}

// labelText is the episode code, measured and drawn in Go Bold at a given
// capital height. Every rune in it is a capital letter or a digit, so the
// capital height is the height of the ink.
type labelText struct {
	font  *opentype.Font
	lines []string
	// capRatio is the capital height per pixel of font size.
	capRatio float64
}

func newLabelText(lines []string) (*labelText, error) {
	f, err := labelFont()
	if err != nil {
		return nil, fmt.Errorf("parse label font: %w", err)
	}
	t := &labelText{font: f, lines: lines}
	face, err := t.face(100)
	if err != nil {
		return nil, err
	}
	t.capRatio = float64(face.Metrics().CapHeight) / 64 / 100
	for _, line := range lines {
		for _, r := range line {
			if _, ok := face.GlyphAdvance(r); !ok {
				return nil, fmt.Errorf("label thumbnail: no glyph for %q", r)
			}
		}
	}
	return t, nil
}

// face returns Go Bold at size pixels. An opentype face holds no
// resources, so callers do not close it.
func (t *labelText) face(size float64) (font.Face, error) {
	face, err := opentype.NewFace(t.font, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		return nil, fmt.Errorf("label font face: %w", err)
	}
	return face, nil
}

// spacing returns the padding around the text and the gap between lines
// for a capital height.
func (t *labelText) spacing(height int) (padding, gap int) {
	return max(2, height*2/7), max(2, height*3/7)
}

// badgeSize returns the size of the badge for the text at a capital height.
func (t *labelText) badgeSize(height int) image.Point {
	face, err := t.face(float64(height) / t.capRatio)
	if err != nil {
		return image.Pt(math.MaxInt32/2, math.MaxInt32/2) // fits nowhere
	}
	width := 0
	for _, line := range t.lines {
		width = max(width, font.MeasureString(face, line).Ceil())
	}
	padding, gap := t.spacing(height)
	return image.Pt(width+2*padding, len(t.lines)*height+(len(t.lines)-1)*gap+2*padding)
}

// draw paints the rounded badge and the text, each line centred in it.
func (t *labelText) draw(canvas *image.RGBA, badge image.Rectangle, height int) {
	padding, gap := t.spacing(height)
	fillRoundedRect(canvas, badge, float32(padding)+1, labelBackground)
	face, err := t.face(float64(height) / t.capRatio)
	if err != nil {
		return
	}
	drawer := font.Drawer{Dst: canvas, Src: labelForeground, Face: face}
	for i, line := range t.lines {
		width := drawer.MeasureString(line)
		left := fixed.I(badge.Min.X) + (fixed.I(badge.Dx())-width)/2
		baseline := badge.Min.Y + padding + (i+1)*height + i*gap
		drawer.Dot = fixed.Point26_6{X: left, Y: fixed.I(baseline)}
		drawer.DrawString(line)
	}
}

// fillRoundedRect fills r with src, its corners rounded by radius, with
// anti-aliased edges.
func fillRoundedRect(canvas *image.RGBA, r image.Rectangle, radius float32, src image.Image) {
	w, h := float32(r.Dx()), float32(r.Dy())
	radius = min(radius, w/2, h/2)
	z := vector.NewRasterizer(r.Dx(), r.Dy())
	z.MoveTo(radius, 0)
	z.LineTo(w-radius, 0)
	z.QuadTo(w, 0, w, radius)
	z.LineTo(w, h-radius)
	z.QuadTo(w, h, w-radius, h)
	z.LineTo(radius, h)
	z.QuadTo(0, h, 0, h-radius)
	z.LineTo(0, radius)
	z.QuadTo(0, 0, radius, 0)
	z.ClosePath()
	z.Draw(canvas, r, src, image.Point{})
}

// drawCheck draws the watched mark in the square r: a green disc with a
// white tick.
func drawCheck(canvas *image.RGBA, r image.Rectangle) {
	side := float32(r.Dx())
	disc := vector.NewRasterizer(r.Dx(), r.Dy())
	// A circle from four cubic Béziers, with control points 0.5523 of the
	// radius along the tangents: within 0.03% of round.
	c := side / 2
	k := c * 0.5523
	disc.MoveTo(side, c)
	disc.CubeTo(side, c+k, c+k, side, c, side)
	disc.CubeTo(c-k, side, 0, c+k, 0, c)
	disc.CubeTo(0, c-k, c-k, 0, c, 0)
	disc.CubeTo(c+k, 0, side, c-k, side, c)
	disc.ClosePath()
	disc.Draw(canvas, r, checkBackground, image.Point{})

	// The tick: two strokes as quadrilaterals, each extended by half the
	// stroke width at the elbow so the corner is filled.
	tick := vector.NewRasterizer(r.Dx(), r.Dy())
	half := side * 0.065
	points := [3][2]float32{{0.28, 0.52}, {0.44, 0.68}, {0.73, 0.36}}
	for i := 0; i < 2; i++ {
		x0, y0 := points[i][0]*side, points[i][1]*side
		x1, y1 := points[i+1][0]*side, points[i+1][1]*side
		length := float32(math.Hypot(float64(x1-x0), float64(y1-y0)))
		dx, dy := (x1-x0)/length*half, (y1-y0)/length*half
		if i == 0 {
			x1, y1 = x1+dx, y1+dy
		} else {
			x0, y0 = x0-dx, y0-dy
		}
		tick.MoveTo(x0-dy, y0+dx)
		tick.LineTo(x1-dy, y1+dx)
		tick.LineTo(x1+dy, y1-dx)
		tick.LineTo(x0+dy, y0-dx)
		tick.ClosePath()
	}
	tick.Draw(canvas, r, labelForeground, image.Point{})
}
