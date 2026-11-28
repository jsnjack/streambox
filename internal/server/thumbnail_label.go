package server

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
)

const (
	labelGlyphWidth  = 5
	labelGlyphHeight = 7
	labelMaxScale    = 2 // 14-pixel-high text: legible on a 160-pixel thumbnail.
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

var (
	labelBackground = image.NewUniform(color.NRGBA{A: 176})
	labelForeground = image.NewUniform(color.White)
)

// labelThumbnail draws text in a dark badge in the top-left corner of a JPEG
// thumbnail, so a TV episode is recognisable before its title is read. The
// image keeps its dimensions. Text that does not fit leaves the image as is.
func labelThumbnail(data []byte, text string) ([]byte, error) {
	if text == "" {
		return data, nil
	}
	for _, r := range text {
		if _, ok := labelGlyphs[r]; !ok {
			return nil, fmt.Errorf("label thumbnail: no glyph for %q", r)
		}
	}
	frame, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode thumbnail for label: %w", err)
	}
	bounds := frame.Bounds()
	runes := []rune(text)
	scale := labelMaxScale
	var badge image.Rectangle
	for ; scale > 0; scale-- {
		padding := 2 * scale
		width := (len(runes)*(labelGlyphWidth+1)-1)*scale + 2*padding
		height := labelGlyphHeight*scale + 2*padding
		badge = image.Rect(0, 0, width, height).Add(bounds.Min).Add(image.Pt(labelMargin, labelMargin))
		if badge.Max.X+labelMargin <= bounds.Max.X && badge.Max.Y+labelMargin <= bounds.Max.Y {
			break
		}
	}
	if scale == 0 {
		return data, nil
	}
	canvas := image.NewRGBA(bounds)
	draw.Draw(canvas, bounds, frame, bounds.Min, draw.Src)
	draw.Draw(canvas, badge, labelBackground, image.Point{}, draw.Over)
	origin := badge.Min.Add(image.Pt(2*scale, 2*scale))
	for i, r := range runes {
		left := origin.X + i*(labelGlyphWidth+1)*scale
		for y, row := range labelGlyphs[r] {
			for x, pixel := range row {
				if pixel != '#' {
					continue
				}
				dot := image.Rect(0, 0, scale, scale).Add(image.Pt(left+x*scale, origin.Y+y*scale))
				draw.Draw(canvas, dot, labelForeground, image.Point{}, draw.Src)
			}
		}
	}
	var output bytes.Buffer
	if err := jpeg.Encode(&output, canvas, &jpeg.Options{Quality: labelQuality}); err != nil {
		return nil, fmt.Errorf("encode labelled thumbnail: %w", err)
	}
	return output.Bytes(), nil
}
