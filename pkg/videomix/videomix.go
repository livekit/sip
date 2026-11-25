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

// Package videomix composes the video of a room into one picture for SIP endpoints, which
// receive a single video stream.
//
// One Mixer serves every SIP call in a room on this node. Room tracks are decoded once each,
// composed into a grid, and encoded once per output group: calls whose endpoints accept the
// same resolution, bitrate and packetization mode share an encoder. Decoding, scaling,
// composition and encoding run inside GStreamer, so raw frames never cross into Go: only RTP
// packets go in and encoded access units come out.
//
// The GStreamer implementation is built with the "gst" build tag. Without it, New returns
// ErrUnavailable and only forwarding (no transcoding) is possible.
package videomix

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/pion/rtp"

	"github.com/livekit/protocol/logger"
)

// ErrUnavailable is returned by New when the binary is built without GStreamer.
var ErrUnavailable = errors.New("video composition unavailable: built without the gst tag")

// Codec is the codec of a room video track fed to the mixer.
type Codec string

const (
	CodecH264 Codec = "H264"
	CodecVP8  Codec = "VP8"
)

// HWAccel selects hardware video acceleration.
type HWAccel string

const (
	HWAccelAuto  HWAccel = "auto"  // use VA-API or NVENC when present, else software
	HWAccelVAAPI HWAccel = "vaapi" // Intel/AMD via /dev/dri
	HWAccelNVENC HWAccel = "nvenc" // NVIDIA
	HWAccelNone  HWAccel = "none"  // software only (x264 / libav)
)

// Config configures a Mixer.
type Config struct {
	// Width and Height of the composed picture. Outputs are scaled down from it.
	Width, Height int
	// FPS of the composed picture.
	FPS     int
	HWAccel HWAccel
	// KeyframeMinInterval rate-limits forced keyframes per output group.
	KeyframeMinInterval time.Duration
	Log                 logger.Logger
}

func (c *Config) applyDefaults() {
	if c.Width <= 0 || c.Height <= 0 {
		c.Width, c.Height = 1280, 720
	}
	c.Width, c.Height = even(c.Width), even(c.Height)
	if c.FPS <= 0 {
		c.FPS = 15
	}
	if c.HWAccel == "" {
		c.HWAccel = HWAccelAuto
	}
	if c.KeyframeMinInterval <= 0 {
		c.KeyframeMinInterval = time.Second
	}
	if c.Log == nil {
		c.Log = logger.GetLogger()
	}
}

// OutputSpec is what an output group sends. Calls with equal specs share an encoder.
type OutputSpec struct {
	Width, Height int
	BitrateKbps   int
	// PacketizationMode is the H.264 RTP packetization mode (RFC 6184): 1 (FU-A/STAP-A) or 0 (single NAL units).
	PacketizationMode int
}

func (s OutputSpec) String() string {
	return fmt.Sprintf("%dx%d@%dkbps/pm%d", s.Width, s.Height, s.BitrateKbps, s.PacketizationMode)
}

// normalize rounds the spec so that endpoints with nearly equal capabilities share an encoder.
func (s OutputSpec) normalize(max Config) OutputSpec {
	if s.Width <= 0 || s.Height <= 0 || s.Width > max.Width || s.Height > max.Height {
		s.Width, s.Height = max.Width, max.Height
	}
	s.Width, s.Height = even(s.Width), even(s.Height)
	// Bitrate tiers: 256, 384, 512, 768, 1024, 1536, 2048, ... (powers of two and their midpoints).
	if s.BitrateKbps <= 0 {
		s.BitrateKbps = 1024
	}
	s.BitrateKbps = bitrateTier(s.BitrateKbps)
	if s.PacketizationMode != 0 {
		s.PacketizationMode = 1
	}
	return s
}

func bitrateTier(kbps int) int {
	tier := 256
	for {
		half := tier + tier/2
		if half > kbps {
			return tier
		}
		if tier*2 > kbps {
			return half
		}
		tier *= 2
	}
}

func even(v int) int { return v &^ 1 }

// Rect is a tile of the composed picture.
type Rect struct {
	X, Y, W, H int
}

// gridLayout places n tiles in a near-square grid of a w×h picture, keeping 16:9 tiles centred.
func gridLayout(n, w, h int) []Rect {
	if n <= 0 {
		return nil
	}
	cols := int(math.Ceil(math.Sqrt(float64(n))))
	rows := (n + cols - 1) / cols
	cellW, cellH := w/cols, h/rows
	// Fit a 16:9 tile in each cell.
	tileW, tileH := cellW, cellW*9/16
	if tileH > cellH {
		tileH, tileW = cellH, cellH*16/9
	}
	tileW, tileH = even(tileW), even(tileH)
	out := make([]Rect, 0, n)
	for i := range n {
		row, col := i/cols, i%cols
		// Centre a short last row.
		inRow := cols
		if row == rows-1 && n%cols != 0 {
			inRow = n % cols
		}
		offX := (w - inRow*cellW) / 2
		out = append(out, Rect{
			X: even(offX + col*cellW + (cellW-tileW)/2),
			Y: even(row*cellH + (cellH-tileH)/2),
			W: tileW,
			H: tileH,
		})
	}
	return out
}

// Input receives the RTP packets of one room video track.
type Input interface {
	WriteRTP(p *rtp.Packet) error
}

// Output is one call's subscription to an output group.
type Output interface {
	// Spec is the group's normalized spec.
	Spec() OutputSpec
	// RequestKeyframe forces a keyframe on the group's encoder (rate-limited).
	RequestKeyframe()
	// Close stops delivery to this call. The group's encoder stops with its last subscriber.
	Close()
}

// Mixer composes room video for SIP calls.
type Mixer interface {
	// AddInput adds a room track to the composition. id identifies it in RemoveInput.
	AddInput(id string, codec Codec) (Input, error)
	RemoveInput(id string)
	// AddOutput subscribes a call to the composed video. onPacket receives RTP packets with a
	// continuous sequence and timeline; the caller rewrites SSRC and payload type.
	AddOutput(spec OutputSpec, onPacket func(p *rtp.Packet)) (Output, error)
	// Stats reports the current inputs and encoder groups.
	Stats() Stats
	Close()
}

// Stats describes a mixer's load.
type Stats struct {
	Inputs  int
	Groups  int
	Outputs int
}
