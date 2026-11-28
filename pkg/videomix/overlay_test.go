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
	"image/png"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInitials(t *testing.T) {
	for name, want := range map[string]string{
		"Sumeet Tiwari":        "ST",
		"Phone 61":             "P6",
		"alice":                "A",
		"jean-luc picard":      "JP",
		"  Dr. Ada   Lovelace": "DL",
		"élodie durand":        "ÉD",
		"😀":                    "?",
		"":                     "?",
	} {
		assert.Equal(t, want, initials(name), name)
	}
}

func TestFitText(t *testing.T) {
	f := face(false, 20)
	require.NotNil(t, f)
	assert.Equal(t, "Alice", fitText(f, "Alice", 200))
	long := strings.Repeat("Bartholomew ", 10)
	got := fitText(f, long, 120)
	assert.True(t, strings.HasSuffix(got, "…"), got)
	assert.LessOrEqual(t, textWidth(f, got), 120)
}

func TestRenderOverlay(t *testing.T) {
	rects := gridLayout(3, 1280, 720)
	tiles := []Tile{
		{Kind: TileVideo, Rect: rects[0], Identity: "alice", Name: "Alice Smith", InputID: "TR_a"},
		{Kind: TileAvatar, Rect: rects[1], Identity: "bob", Name: "Bob Jones"},
		{Kind: TileOverflow, Rect: rects[2], Overflow: 4},
	}
	img := renderOverlay(tiles, 1280, 720)
	alpha := func(x, y int) uint8 { return img.RGBAAt(x, y).A }

	// The video tile is transparent, except its name label at the bottom left.
	v := rects[0]
	assert.Zero(t, alpha(v.X+v.W/2, v.Y+v.H/2), "video shows through")
	size := labelSize(v.H)
	assert.NotZero(t, alpha(v.X+size, v.Y+v.H-size), "label at the bottom left")
	assert.Zero(t, alpha(v.X+v.W-size, v.Y+v.H-size), "label is short")

	// The camera-off tile is opaque, with the avatar circle's colour in the centre.
	a := rects[1]
	assert.Equal(t, uint8(0xff), alpha(a.X+5, a.Y+5))
	d := min(a.W, a.H) * 2 / 5
	ring := img.RGBAAt(a.X+a.W/2-d/2+d/10, a.Y+a.H/2-a.H/20)
	assert.Equal(t, avatarColor("bob"), ring, "avatar colour left of the initials")

	// The "+N" tile is opaque.
	o := rects[2]
	assert.Equal(t, uint8(0xff), alpha(o.X+5, o.Y+5))

	pix := straightAlpha(img)
	assert.Len(t, pix, 1280*720*4)

	if dir := os.Getenv("VIDEOMIX_OVERLAY_PNG"); dir != "" {
		f, err := os.Create(dir)
		require.NoError(t, err)
		defer f.Close()
		require.NoError(t, png.Encode(f, img))
	}
}
