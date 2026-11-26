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
	"bytes"
	"testing"
	"time"

	"github.com/pion/rtp/codecs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGridLayout(t *testing.T) {
	assert.Nil(t, gridLayout(0, 1280, 720))
	assert.Equal(t, []Rect{{0, 0, 1280, 720}}, gridLayout(1, 1280, 720))

	two := gridLayout(2, 1280, 720)
	require.Len(t, two, 2)
	assert.Equal(t, 640, two[0].W)
	assert.Equal(t, 360, two[0].H, "16:9 tiles")
	assert.Equal(t, two[0].Y, two[1].Y, "same row")

	five := gridLayout(5, 1280, 720) // 3x2, last row of 2 centred
	require.Len(t, five, 5)
	for _, r := range five {
		assert.Zero(t, r.X%2)
		assert.Zero(t, r.Y%2)
		assert.Zero(t, r.W%2)
		assert.LessOrEqual(t, r.X+r.W, 1280)
		assert.LessOrEqual(t, r.Y+r.H, 720)
	}
	assert.Greater(t, five[3].X, five[0].X, "short last row is centred")

	for n := 1; n <= 16; n++ {
		rects := gridLayout(n, 1280, 720)
		for i := range rects {
			for j := i + 1; j < len(rects); j++ {
				a, b := rects[i], rects[j]
				overlap := a.X < b.X+b.W && b.X < a.X+a.W && a.Y < b.Y+b.H && b.Y < a.Y+a.H
				assert.False(t, overlap, "n=%d tiles %d and %d overlap", n, i, j)
			}
		}
	}
}

func TestViewLayout(t *testing.T) {
	cam := func(id, owner string) layoutInput {
		return layoutInput{ID: id, Owner: owner, Kind: InputCamera, Visible: true}
	}
	screen := func(id, owner string) layoutInput {
		return layoutInput{ID: id, Owner: owner, Kind: InputScreen, Visible: true}
	}
	full := Rect{0, 0, 1280, 720}

	t.Run("grid of cameras", func(t *testing.T) {
		got := viewLayout([]layoutInput{cam("a", "pa"), cam("b", "pb")}, View{}, 1280, 720)
		assert.Equal(t, map[string]Rect{"a": gridLayout(2, 1280, 720)[0], "b": gridLayout(2, 1280, 720)[1]}, got)
	})
	t.Run("excluded owner", func(t *testing.T) {
		got := viewLayout([]layoutInput{cam("a", "poly"), cam("b", "web")}, View{Exclude: "poly"}, 1280, 720)
		assert.Equal(t, map[string]Rect{"b": full}, got, "the other camera fills the picture")
		assert.Empty(t, viewLayout([]layoutInput{cam("a", "poly")}, View{Exclude: "poly"}, 1280, 720), "nothing else: black")
	})
	t.Run("hidden input", func(t *testing.T) {
		b := cam("b", "pb")
		b.Visible = false
		got := viewLayout([]layoutInput{cam("a", "pa"), b}, View{}, 1280, 720)
		assert.Equal(t, map[string]Rect{"a": full}, got)
	})
	t.Run("screen share alone", func(t *testing.T) {
		got := viewLayout([]layoutInput{cam("a", "pa"), screen("s", "pb"), cam("c", "pc")}, View{Exclude: "pa"}, 1280, 720)
		assert.Equal(t, map[string]Rect{"s": full}, got, "cameras are hidden while sharing")
	})
	t.Run("latest screen share wins", func(t *testing.T) {
		got := viewLayout([]layoutInput{screen("s1", "pa"), screen("s2", "pb")}, View{}, 1280, 720)
		assert.Equal(t, map[string]Rect{"s2": full}, got)
	})
	t.Run("solo", func(t *testing.T) {
		inputs := []layoutInput{cam("a", "pa"), cam("b", "pb"), screen("s", "pc")}
		got := viewLayout(inputs, View{Solo: "b", Exclude: "pb"}, 1280, 720)
		assert.Equal(t, map[string]Rect{"b": full}, got, "only the solo input, even while sharing")
		inputs[1].Visible = false
		assert.Empty(t, viewLayout(inputs, View{Solo: "b"}, 1280, 720), "camera off: black")
		assert.Empty(t, viewLayout(inputs, View{Solo: "gone"}, 1280, 720))
	})
	t.Run("hidden screen share", func(t *testing.T) {
		s := screen("s", "pb")
		s.Visible = false
		got := viewLayout([]layoutInput{cam("a", "pa"), s}, View{}, 1280, 720)
		assert.Equal(t, map[string]Rect{"a": full}, got, "the grid comes back")
	})
}

func TestOutputSpecNormalize(t *testing.T) {
	max := Config{Width: 1280, Height: 720}
	s := OutputSpec{Width: 641, Height: 361, BitrateKbps: 900, PacketizationMode: 1}.normalize(max)
	assert.Equal(t, OutputSpec{Width: 640, Height: 360, BitrateKbps: 768, PacketizationMode: 1}, s)

	s = OutputSpec{Width: 1920, Height: 1080}.normalize(max)
	assert.Equal(t, 1280, s.Width, "never larger than the composed picture")
	assert.Equal(t, 1024, s.BitrateKbps, "default bitrate")
	assert.Equal(t, 0, s.PacketizationMode)

	// Endpoints with nearly the same bandwidth share an encoder.
	a := OutputSpec{Width: 1280, Height: 720, BitrateKbps: 1900}.normalize(max)
	b := OutputSpec{Width: 1280, Height: 720, BitrateKbps: 2000}.normalize(max)
	assert.Equal(t, a, b)

	for _, c := range []struct{ in, out int }{{100, 256}, {300, 256}, {384, 384}, {500, 384}, {512, 512}, {1500, 1024}, {1536, 1536}, {6000, 4096}} {
		assert.Equal(t, c.out, bitrateTier(c.in), "tier of %d", c.in)
	}
}

func annexB(nals ...[]byte) []byte {
	var b []byte
	for i, n := range nals {
		if i == 0 {
			b = append(b, 0, 0, 0, 1)
		} else {
			b = append(b, 0, 0, 1)
		}
		b = append(b, n...)
	}
	return b
}

func TestSplitAnnexB(t *testing.T) {
	sps := []byte{0x67, 0x42, 0xe0, 0x1f}
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	idr := []byte{0x65, 0x88, 0x84, 0x00, 0x10}
	assert.Equal(t, [][]byte{sps, pps, idr}, splitAnnexB(annexB(sps, pps, idr)))
	assert.Nil(t, splitAnnexB([]byte{1, 2, 3}))
}

func TestPacketizerModes(t *testing.T) {
	sps := []byte{0x67, 0x42, 0xe0, 0x1f}
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	idr := append([]byte{0x65}, bytes.Repeat([]byte{0xab}, 3000)...)
	slice1 := append([]byte{0x65}, bytes.Repeat([]byte{0xcd}, 900)...)
	slice2 := append([]byte{0x65}, bytes.Repeat([]byte{0xef}, 900)...)

	t.Run("mode 1 fragments large NAL units", func(t *testing.T) {
		p := newH264Packetizer(1)
		pkts := p.packetize(annexB(sps, pps, idr), 100*time.Millisecond, nil)
		require.Greater(t, len(pkts), 3)
		for i, pkt := range pkts {
			assert.LessOrEqual(t, len(pkt.Payload), rtpMTU)
			assert.Equal(t, i == len(pkts)-1, pkt.Marker, "marker on the last packet only")
			assert.Equal(t, pkts[0].Timestamp, pkt.Timestamp, "one access unit, one timestamp")
			if i > 0 {
				assert.Equal(t, pkts[i-1].SequenceNumber+1, pkt.SequenceNumber)
			}
		}
		// Depacketizing gives back the access unit.
		var dep codecs.H264Packet
		var out []byte
		for _, pkt := range pkts {
			b, err := dep.Unmarshal(pkt.Payload)
			require.NoError(t, err)
			out = append(out, b...)
		}
		assert.Equal(t, [][]byte{sps, pps, idr}, splitAnnexB(out))

		next := p.packetize(annexB(slice1), 166*time.Millisecond, nil)
		assert.Equal(t, uint32(66*90), next[0].Timestamp-pkts[0].Timestamp, "90 kHz timeline")
		assert.Equal(t, pkts[len(pkts)-1].SequenceNumber+1, next[0].SequenceNumber)
	})

	t.Run("mode 0 sends single NAL units", func(t *testing.T) {
		p := newH264Packetizer(0)
		pkts := p.packetize(annexB(sps, pps, slice1, slice2), 0, nil)
		require.Len(t, pkts, 4)
		for _, pkt := range pkts {
			typ := pkt.Payload[0] & 0x1f
			assert.True(t, typ >= 1 && typ <= 23, "no STAP-A or FU-A in mode 0, got %d", typ)
		}
		assert.Equal(t, sps, pkts[0].Payload)
		assert.True(t, pkts[3].Marker)

		// A NAL unit larger than the MTU cannot be sent in mode 0.
		pkts = p.packetize(annexB(idr), 0, nil)
		assert.Empty(t, pkts)
		assert.Equal(t, uint64(1), p.dropped)
	})
}
