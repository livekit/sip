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
// One Mixer serves every SIP call in a room on this node. Room tracks are decoded once each
// and composed into a grid, or a screen share alone, once per view: a view leaves out one
// participant's tracks, so a SIP endpoint never sees its own camera. Each view is encoded
// once per output group: calls whose endpoints accept the same resolution, bitrate and
// packetization mode share an encoder. Decoding, scaling,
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
	CodecVP9  Codec = "VP9"
)

// InputKind is what a room track shows.
type InputKind int

const (
	InputCamera InputKind = iota
	InputScreen           // a screen share: while one is visible, it fills the picture alone
)

// InputInfo describes a room track fed to the mixer.
type InputInfo struct {
	// Owner is the identity of the participant that publishes the track. Outputs that
	// exclude this identity never show it.
	Owner string
	Kind  InputKind
	Codec Codec
}

// HWAccel selects hardware video acceleration.
type HWAccel string

const (
	HWAccelAuto  HWAccel = "auto"  // use VA-API or NVENC when present, else software
	HWAccelVAAPI HWAccel = "vaapi" // Intel/AMD via /dev/dri
	HWAccelNVENC HWAccel = "nvenc" // NVIDIA
	HWAccelNone  HWAccel = "none"  // software only (x264 / libav)
)

// DefaultMaxTiles is the default number of tiles in a grid (3×3).
const DefaultMaxTiles = 9

// Config configures a Mixer.
type Config struct {
	// Width and Height of the composed picture. Outputs are scaled down from it.
	Width, Height int
	// FPS of the composed picture.
	FPS     int
	HWAccel HWAccel
	// KeyframeMinInterval rate-limits forced keyframes per output group.
	KeyframeMinInterval time.Duration
	// MaxTiles is the most tiles a grid shows (default 9, at least 2). With more participants,
	// the last tile shows how many have none, and recent speakers get the others.
	MaxTiles int
	// SpeakerDwell is the least time between two promotions of a speaker to a tile (default 2s).
	SpeakerDwell time.Duration
	// OnLayout, if set, is called (on its own goroutine) when the set of participants shown on
	// grids changes. See Mixer.ShownParticipants.
	OnLayout func()
	Log      logger.Logger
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
	if c.MaxTiles <= 0 {
		c.MaxTiles = DefaultMaxTiles
	}
	c.MaxTiles = max(c.MaxTiles, 2)
	if c.SpeakerDwell <= 0 {
		c.SpeakerDwell = 2 * time.Second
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

// View selects what a composed picture shows. Outputs with equal views share one composition.
type View struct {
	// Exclude leaves out the inputs owned by this identity, typically the SIP call's own
	// participant. "" leaves out nothing.
	Exclude string
	// Solo, if set, shows only the input with this ID, full frame: one room track transcoded
	// for an endpoint that cannot receive it as published. Exclude is then ignored.
	Solo string
}

func (v View) String() string {
	if v.Solo != "" {
		return "solo:" + v.Solo
	}
	return "exclude:" + v.Exclude
}

// layoutInput is an input as the layout sees it.
type layoutInput struct {
	ID      string
	Owner   string
	Kind    InputKind
	Visible bool
}

// soloLayout places a solo view: its one input full frame while it is visible.
// Inputs missing from the result are not shown.
func soloLayout(inputs []layoutInput, solo string, w, h int) map[string]Rect {
	for _, in := range inputs {
		if in.ID == solo && in.Visible {
			return map[string]Rect{in.ID: {0, 0, w, h}}
		}
	}
	return map[string]Rect{}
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
//
// Each room track is decoded once. Outputs with the same View share one composed picture,
// and outputs of a view with equal specs share an encoder.
type Mixer interface {
	// AddInput adds a room track to the composition. id identifies it in SetInputVisible
	// and RemoveInput. A new input is visible.
	AddInput(id string, info InputInfo) (Input, error)
	// SetInputVisible shows or hides an input, e.g. when its camera is turned off or on.
	SetInputVisible(id string, visible bool)
	RemoveInput(id string)
	// SetParticipant adds or updates a room participant: grids give a tile to people (camera on
	// or off) and to participants with a camera on, named at the bottom left.
	SetParticipant(p Participant)
	RemoveParticipant(identity string)
	// SetActiveSpeakers reports the room's current speakers, loudest first. When a grid has more
	// participants than tiles, recent speakers get the tiles.
	SetActiveSpeakers(identities []string)
	// ShownParticipants are the identities on a tile of some grid view, or presenting.
	// Cameras of other participants need not be fed.
	ShownParticipants() map[string]bool
	// AddOutput subscribes a call to a composed picture, as selected by view.
	// onPacket receives RTP packets with a continuous sequence and timeline; the caller
	// rewrites SSRC and payload type.
	AddOutput(spec OutputSpec, view View, onPacket func(p *rtp.Packet)) (Output, error)
	// Stats reports the current inputs, views and encoder groups.
	Stats() Stats
	Close()
}

// Stats describes a mixer's load.
type Stats struct {
	Inputs  int
	Views   int
	Groups  int
	Outputs int
}
