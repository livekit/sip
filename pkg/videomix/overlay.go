// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package videomix

import (
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// The overlay is drawn over a grid's cameras: transparent over video, with each tile's name at
// the bottom left; opaque initials tiles for cameras that are off; a "+N" tile.

var (
	tileBackground     = color.RGBA{0x2b, 0x2d, 0x31, 0xff}
	overflowBackground = color.RGBA{0x3c, 0x40, 0x43, 0xff}
	labelBackground    = color.RGBA{0, 0, 0, 0x8c} // premultiplied: black at 55%
	// Avatar circle colours, picked by identity.
	avatarColors = []color.RGBA{
		{0x1a, 0x73, 0xe8, 0xff}, {0xd9, 0x30, 0x25, 0xff}, {0x18, 0x80, 0x38, 0xff},
		{0xe3, 0x74, 0x00, 0xff}, {0x93, 0x34, 0xe6, 0xff}, {0x00, 0x7b, 0x83, 0xff},
		{0xc5, 0x22, 0x1f, 0xff}, {0x5f, 0x63, 0x68, 0xff},
	}
)

type fontKey struct {
	bold bool
	size int
}

var (
	fontOnce      sync.Once
	regular, bold *opentype.Font
	fontErr       error
	facesMu       sync.Mutex
	faces         = make(map[fontKey]font.Face)
)

func face(isBold bool, size int) font.Face {
	fontOnce.Do(func() {
		if regular, fontErr = opentype.Parse(goregular.TTF); fontErr == nil {
			bold, fontErr = opentype.Parse(gobold.TTF)
		}
	})
	if fontErr != nil {
		return nil
	}
	size = max(size, 6)
	k := fontKey{isBold, size}
	facesMu.Lock()
	defer facesMu.Unlock()
	if f := faces[k]; f != nil {
		return f
	}
	src := regular
	if isBold {
		src = bold
	}
	f, err := opentype.NewFace(src, &opentype.FaceOptions{Size: float64(size), DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		return nil
	}
	faces[k] = f
	return f
}

// initials are the first letters of a name's first and last words, upper case: "Sumeet Tiwari"
// is "ST", "Phone 61" is "P6", "alice" is "A". A name without letters or digits gives "?".
func initials(name string) string {
	var words []string
	for _, w := range strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		words = append(words, w)
	}
	if len(words) == 0 {
		return "?"
	}
	first, _ := utf8.DecodeRuneInString(words[0])
	out := string(unicode.ToUpper(first))
	if len(words) > 1 {
		last, _ := utf8.DecodeRuneInString(words[len(words)-1])
		out += string(unicode.ToUpper(last))
	}
	return out
}

func avatarColor(identity string) color.RGBA {
	h := fnv.New32a()
	_, _ = h.Write([]byte(identity))
	return avatarColors[h.Sum32()%uint32(len(avatarColors))]
}

// shapeMask is an anti-aliased mask of a rounded rectangle (a circle when the radius is half the size).
type shapeMask struct {
	r   image.Rectangle
	rad float64
}

func (m shapeMask) ColorModel() color.Model { return color.AlphaModel }
func (m shapeMask) Bounds() image.Rectangle { return m.r }
func (m shapeMask) At(x, y int) color.Color {
	// Distance from the pixel centre to the inner rectangle, minus the radius.
	px, py := float64(x)+0.5, float64(y)+0.5
	minX, minY := float64(m.r.Min.X)+m.rad, float64(m.r.Min.Y)+m.rad
	maxX, maxY := float64(m.r.Max.X)-m.rad, float64(m.r.Max.Y)-m.rad
	dx := math.Max(math.Max(minX-px, px-maxX), 0)
	dy := math.Max(math.Max(minY-py, py-maxY), 0)
	d := math.Hypot(dx, dy) - m.rad
	cov := math.Min(math.Max(0.5-d, 0), 1)
	return color.Alpha{A: uint8(cov * 255)}
}

func fillShape(dst draw.Image, r image.Rectangle, rad float64, c color.Color) {
	draw.DrawMask(dst, r, image.NewUniform(c), image.Point{}, shapeMask{r: r, rad: rad}, r.Min, draw.Over)
}

// textWidth is the advance of s in f, in pixels.
func textWidth(f font.Face, s string) int { return font.MeasureString(f, s).Ceil() }

// fitText shortens s with "…" until it fits in width pixels.
func fitText(f font.Face, s string, width int) string {
	if textWidth(f, s) <= width {
		return s
	}
	runes := []rune(s)
	for len(runes) > 0 {
		runes = runes[:len(runes)-1]
		if t := strings.TrimRightFunc(string(runes), unicode.IsSpace) + "…"; textWidth(f, t) <= width {
			return t
		}
	}
	return ""
}

func drawText(dst draw.Image, f font.Face, s string, x, baseline int, c color.Color) {
	d := font.Drawer{Dst: dst, Src: image.NewUniform(c), Face: f, Dot: fixed.P(x, baseline)}
	d.DrawString(s)
}

// drawCentered draws s centred, horizontally and on its cap height, in r.
func drawCentered(dst draw.Image, f font.Face, s string, r image.Rectangle, c color.Color) {
	b, _ := font.BoundString(f, s)
	w := (b.Max.X - b.Min.X).Ceil()
	h := (b.Max.Y - b.Min.Y).Ceil()
	x := r.Min.X + (r.Dx()-w)/2 - b.Min.X.Floor()
	y := r.Min.Y + (r.Dy()-h)/2 - b.Min.Y.Floor()
	drawText(dst, f, s, x, y, c)
}

// labelSize is the name label's font size for a tile: a tenth of its height, within 14..32
// pixels, so names stay legible once the picture is scaled down for an endpoint.
func labelSize(tileH int) int {
	return min(max(tileH/10, 14), 32)
}

// drawLabel draws a tile's name at its bottom left, on a dark rounded background.
func drawLabel(dst draw.Image, r image.Rectangle, name string) {
	size := labelSize(r.Dy())
	f := face(false, size)
	if f == nil || name == "" {
		return
	}
	margin, pad := size/2, size*2/5
	boxH := size * 8 / 5
	text := fitText(f, name, r.Dx()-2*margin-2*pad)
	if text == "" {
		return
	}
	box := image.Rect(r.Min.X+margin, r.Max.Y-margin-boxH, r.Min.X+margin+textWidth(f, text)+2*pad, r.Max.Y-margin)
	fillShape(dst, box, float64(boxH)/4, labelBackground)
	m := f.Metrics()
	// Centre the text's ascent+descent in the box.
	baseline := box.Min.Y + (boxH+(m.Ascent-m.Descent).Ceil())/2
	drawText(dst, f, text, box.Min.X+pad, baseline, color.White)
}

func rectOf(t Tile) image.Rectangle {
	return image.Rect(t.Rect.X, t.Rect.Y, t.Rect.X+t.Rect.W, t.Rect.Y+t.Rect.H)
}

// renderOverlay draws the overlay of a planned grid picture, w×h. The result is premultiplied;
// straightAlpha converts it for GStreamer.
func renderOverlay(tiles []Tile, w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for _, t := range tiles {
		r := rectOf(t).Intersect(img.Bounds())
		if r.Empty() {
			continue
		}
		switch t.Kind {
		case TileVideo:
			drawLabel(img, r, t.Name)
		case TileScreen:
			drawLabel(img, r, t.Name+" (presenting)")
		case TileAvatar:
			draw.Draw(img, r, image.NewUniform(tileBackground), image.Point{}, draw.Src)
			d := min(r.Dx(), r.Dy()) * 2 / 5
			c := image.Rect(0, 0, d, d).Add(image.Pt(r.Min.X+(r.Dx()-d)/2, r.Min.Y+(r.Dy()-d)/2-r.Dy()/20))
			fillShape(img, c, float64(d)/2, avatarColor(t.Identity))
			if f := face(true, d*2/5); f != nil {
				drawCentered(img, f, initials(t.Name), c, color.White)
			}
			drawLabel(img, r, t.Name)
		case TileOverflow:
			draw.Draw(img, r, image.NewUniform(overflowBackground), image.Point{}, draw.Src)
			if f := face(true, min(r.Dx(), r.Dy())/4); f != nil {
				drawCentered(img, f, fmt.Sprintf("+%d", t.Overflow), r, color.White)
			}
		}
	}
	return img
}

// straightAlpha converts a premultiplied image to straight-alpha RGBA bytes, the layout of
// GStreamer's RGBA format.
func straightAlpha(img *image.RGBA) []byte {
	out := image.NewNRGBA(img.Bounds())
	draw.Draw(out, out.Bounds(), img, img.Bounds().Min, draw.Src)
	return out.Pix
}
