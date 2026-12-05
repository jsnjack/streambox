package server

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"testing"
)

func grayJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	frame := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(frame, frame.Bounds(), image.NewUniform(color.Gray{Y: 128}), image.Point{}, draw.Src)
	var output bytes.Buffer
	if err := jpeg.Encode(&output, frame, nil); err != nil {
		t.Fatalf("encode test frame: %v", err)
	}
	return output.Bytes()
}

func luma(frame image.Image, x, y int) uint8 {
	return color.GrayModel.Convert(frame.At(x, y)).(color.Gray).Y
}

func rgb(frame image.Image, x, y int) (r, g, b uint8) {
	c := color.NRGBAModel.Convert(frame.At(x, y)).(color.NRGBA)
	return c.R, c.G, c.B
}

// countPixels counts the pixels in area for which match is true.
func countPixels(frame image.Image, area image.Rectangle, match func(r, g, b uint8) bool) int {
	count := 0
	area = area.Intersect(frame.Bounds())
	for y := area.Min.Y; y < area.Max.Y; y++ {
		for x := area.Min.X; x < area.Max.X; x++ {
			if match(rgb(frame, x, y)) {
				count++
			}
		}
	}
	return count
}

func isWhite(r, g, b uint8) bool { return r > 200 && g > 200 && b > 200 }
func isGreen(r, g, b uint8) bool { return int(g) > int(r)+60 && int(g) > int(b)+40 }

// isUnchanged accepts the test frame's gray, allowing for JPEG noise.
func isUnchanged(r, g, b uint8) bool {
	for _, c := range []uint8{r, g, b} {
		if c < 112 || c > 144 {
			return false
		}
	}
	return true
}

// isShaded accepts the test frame's gray darkened by the watched shade.
func isShaded(r, g, b uint8) bool {
	for _, c := range []uint8{r, g, b} {
		if c < 55 || c > 95 {
			return false
		}
	}
	return true
}

// tileZones returns the parts of a 160×90 thumbnail an LG TV hides or
// covers: the strips its square crop cuts off, and the play icon and title
// it draws over the square.
func tileZones() map[string]image.Rectangle {
	return map[string]image.Rectangle{
		"left strip":  image.Rect(0, 0, 32, 90),
		"right strip": image.Rect(128, 0, 160, 90),
		"play icon":   image.Rect(35+90*3/4, 0, 125, 90/4),
		"title":       image.Rect(35, 90*4/5, 125, 90),
	}
}

func decodeBadged(t *testing.T, data []byte, width, height int) image.Image {
	t.Helper()
	frame, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode thumbnail with badges: %v", err)
	}
	if got := frame.Bounds(); got.Dx() != width || got.Dy() != height {
		t.Fatalf("bounds = %v, want %dx%d", got, width, height)
	}
	return frame
}

func TestBadgeThumbnailEpisode(t *testing.T) {
	data, err := badgeThumbnail(grayJPEG(t, 160, 90), "S03E08", false)
	if err != nil {
		t.Fatal(err)
	}
	frame := decodeBadged(t, data, 160, 90)
	// The badge starts at the top left of the centre square, x 35 to 125.
	badge := image.Rect(35+labelMargin, labelMargin, 35+labelMargin+42, labelMargin+38)
	if countPixels(frame, badge, isWhite) == 0 {
		t.Error("no episode text drawn at the top left of the centre square")
	}
	if got := luma(frame, badge.Min.X+1, badge.Min.Y+1); got > 80 {
		t.Errorf("badge background luma = %d, want a darkened frame", got)
	}
	for name, zone := range tileZones() {
		if changed := zone.Dx()*zone.Dy() - countPixels(frame, zone, isUnchanged); changed != 0 {
			t.Errorf("%d pixels changed in the %s, which the TV hides", changed, name)
		}
	}
	if n := countPixels(frame, frame.Bounds(), isGreen); n != 0 {
		t.Errorf("%d green pixels on an unwatched thumbnail", n)
	}
}

func TestBadgeThumbnailWatched(t *testing.T) {
	for _, episode := range []string{"", "S12E345"} {
		t.Run("episode="+episode, func(t *testing.T) {
			data, err := badgeThumbnail(grayJPEG(t, 160, 90), episode, true)
			if err != nil {
				t.Fatal(err)
			}
			frame := decodeBadged(t, data, 160, 90)
			if !isShaded(rgb(frame, 0, 0)) {
				t.Errorf("corner colour = %v, want the frame darkened", frame.At(0, 0))
			}
			// The tick sits at the right edge of the centre square (x 35 to
			// 125), centred vertically: 33×30 pixels, or 22×20 when the
			// larger one would touch a long episode code.
			tick := image.Rect(80, 22, 125, 68)
			if countPixels(frame, tick, isGreen) < 22*20*3/4 {
				t.Error("no green watched badge at the right of the centre square")
			}
			if countPixels(frame, tick, isWhite) == 0 {
				t.Error("no tick drawn in the watched badge")
			}
			if episode != "" {
				badge := image.Rect(35, 0, 35+labelMargin+54+2, labelMargin+38+2)
				if n := countPixels(frame, badge, isGreen); n != 0 {
					t.Errorf("watched badge overlaps the episode code by %d pixels", n)
				}
			}
			for name, zone := range tileZones() {
				if n := countPixels(frame, zone, func(r, g, b uint8) bool { return isWhite(r, g, b) || isGreen(r, g, b) }); n != 0 {
					t.Errorf("%d badge pixels in the %s, which the TV hides", n, name)
				}
			}
			episodeText := countPixels(frame, image.Rect(35, 0, 85, 50), isWhite)
			if (episode != "") != (episodeText > 0) {
				t.Errorf("episode text pixels = %d for episode %q", episodeText, episode)
			}
		})
	}
}

func TestBadgeThumbnailFits(t *testing.T) {
	for _, test := range []struct {
		name          string
		width, height int
		episode       string
		watched       bool
		wantUnchanged bool
		wantText      bool
		wantErr       bool
	}{
		{name: "portrait frame", width: 96, height: 160, episode: "S12E345", watched: true, wantText: true},
		{name: "small frame uses smaller text", width: 60, height: 60, episode: "S01E02", wantText: true},
		{name: "frame too small for the episode", width: 20, height: 20, episode: "S01E02", wantUnchanged: true},
		{name: "frame too small for the tick is still shaded", width: 12, height: 12, watched: true},
		{name: "nothing to draw", width: 160, height: 90, wantUnchanged: true},
		{name: "rune without glyph", width: 160, height: 90, episode: "S01x02", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := grayJPEG(t, test.width, test.height)
			data, err := badgeThumbnail(source, test.episode, test.watched)
			if test.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if test.wantUnchanged {
				frame := decodeBadged(t, data, test.width, test.height)
				if n := countPixels(frame, frame.Bounds(), isUnchanged); n != test.width*test.height {
					t.Errorf("%d of %d pixels unchanged", n, test.width*test.height)
				}
				return
			}
			frame := decodeBadged(t, data, test.width, test.height)
			if test.watched && !isShaded(rgb(frame, 0, 0)) {
				t.Errorf("corner colour = %v, want the frame darkened", frame.At(0, 0))
			}
			if got := countPixels(frame, frame.Bounds(), isWhite) > 0; got != test.wantText {
				t.Errorf("text drawn = %v, want %v", got, test.wantText)
			}
		})
	}
}

func TestEpisodeLines(t *testing.T) {
	for episode, want := range map[string][]string{
		"S01E02":  {"S01", "E02"},
		"S12E345": {"S12", "E345"},
		"":        nil,
	} {
		got := episodeLines(episode)
		if len(got) != len(want) {
			t.Errorf("episodeLines(%q) = %q, want %q", episode, got, want)
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("episodeLines(%q) = %q, want %q", episode, got, want)
			}
		}
	}
}

func TestThumbnailLabelGlyphs(t *testing.T) {
	for _, r := range "0123456789SE" {
		t.Run(string(r), func(t *testing.T) {
			glyph, ok := labelGlyphs[r]
			if !ok {
				t.Fatal("missing glyph")
			}
			checkGlyphRows(t, glyph[:], labelGlyphWidth)
		})
	}
	t.Run("tick", func(t *testing.T) { checkGlyphRows(t, checkGlyph, len(checkGlyph[0])) })
}

func checkGlyphRows(t *testing.T, rows []string, width int) {
	t.Helper()
	for y, row := range rows {
		if len(row) != width {
			t.Errorf("row %d has %d pixels, want %d", y, len(row), width)
		}
		for _, pixel := range row {
			if pixel != '#' && pixel != '.' {
				t.Errorf("row %d has pixel %q, want '#' or '.'", y, pixel)
			}
		}
	}
}
