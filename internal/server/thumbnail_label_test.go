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

// brightPixels counts white text pixels in the top-left corner where the
// badge belongs.
func brightPixels(frame image.Image) int {
	count := 0
	for y := 0; y < 30 && y < frame.Bounds().Dy(); y++ {
		for x := 0; x < 90 && x < frame.Bounds().Dx(); x++ {
			if luma(frame, x, y) > 200 {
				count++
			}
		}
	}
	return count
}

func TestLabelThumbnail(t *testing.T) {
	for _, test := range []struct {
		name          string
		width, height int
		text          string
		wantUnchanged bool
		wantErr       bool
	}{
		{name: "landscape episode", width: 160, height: 90, text: "S01E02"},
		{name: "portrait episode", width: 96, height: 160, text: "S12E345"},
		{name: "narrow frame uses smaller text", width: 60, height: 30, text: "S01E02"},
		{name: "frame too small for badge", width: 20, height: 20, text: "S01E02", wantUnchanged: true},
		{name: "no episode", width: 160, height: 90, wantUnchanged: true},
		{name: "rune without glyph", width: 160, height: 90, text: "S01x02", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := grayJPEG(t, test.width, test.height)
			data, err := labelThumbnail(source, test.text)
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
				if !bytes.Equal(data, source) {
					t.Error("thumbnail changed")
				}
				return
			}
			frame, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("decode labelled thumbnail: %v", err)
			}
			if got := frame.Bounds(); got.Dx() != test.width || got.Dy() != test.height {
				t.Fatalf("bounds = %v, want %dx%d", got, test.width, test.height)
			}
			if brightPixels(frame) == 0 {
				t.Error("no badge text drawn in the top-left corner")
			}
			if got := luma(frame, labelMargin+1, labelMargin+1); got > 80 {
				t.Errorf("badge background luma = %d, want a darkened frame", got)
			}
			if got := luma(frame, test.width-1, test.height-1); got < 118 || got > 138 {
				t.Errorf("luma outside the badge = %d, want the original 128", got)
			}
		})
	}
}

func TestThumbnailLabelGlyphs(t *testing.T) {
	for _, r := range "0123456789SE" {
		t.Run(string(r), func(t *testing.T) {
			glyph, ok := labelGlyphs[r]
			if !ok {
				t.Fatal("missing glyph")
			}
			for y, row := range glyph {
				if len(row) != labelGlyphWidth {
					t.Errorf("row %d has %d pixels, want %d", y, len(row), labelGlyphWidth)
				}
				for _, pixel := range row {
					if pixel != '#' && pixel != '.' {
						t.Errorf("row %d has pixel %q, want '#' or '.'", y, pixel)
					}
				}
			}
		})
	}
}
