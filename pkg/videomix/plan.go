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
	"slices"
	"time"
)

// Participant is a room participant as the grid sees it.
type Participant struct {
	Identity string
	// Name is shown on the participant's tile; the identity is shown when it is empty.
	Name string
	// Person is set for SIP/H.323 endpoints and WebRTC users: they get a tile with their camera
	// on or off. Other participants (agents) get one only while Camera is set.
	Person bool
	// Camera is set while the participant publishes a camera that is on. Its video is shown once
	// the camera's input is fed to the mixer; until then the tile shows the initials.
	Camera bool
}

func (p Participant) displayName() string {
	if p.Name != "" {
		return p.Name
	}
	return p.Identity
}

// TileKind is what a grid tile shows.
type TileKind int

const (
	TileVideo    TileKind = iota // a camera, with the name at the bottom left
	TileAvatar                   // camera off: initials in the centre, the name at the bottom left
	TileOverflow                 // "+N": participants without a tile
	TileScreen                   // a screen share filling the picture, with the presenter's name
)

// Tile is one tile of a planned picture.
type Tile struct {
	Kind     TileKind
	Rect     Rect
	Identity string
	Name     string
	InputID  string // the input shown, for TileVideo and TileScreen
	Overflow int    // for TileOverflow
}

// viewPlan is what one view shows.
type viewPlan struct {
	Tiles []Tile
	// Slots are the identities on tiles, in tile order; kept between plans so tiles do not move.
	Slots []string
}

// planState is the room as the planner sees it.
type planState struct {
	participants map[string]Participant
	joinOrder    []string // identities, in the order they joined
	speakers     []string // identities, most recent speaker first
	inputs       []layoutInput
	maxTiles     int
}

// newPlanState is the planner's view of the room. A camera that is on, whose owner is not a known
// participant, still gets a tile.
func newPlanState(participants map[string]Participant, joinOrder, speakers []string, inputs []layoutInput, maxTiles int) *planState {
	st := &planState{
		participants: make(map[string]Participant, len(participants)),
		joinOrder:    slices.Clone(joinOrder),
		speakers:     speakers,
		inputs:       inputs,
		maxTiles:     maxTiles,
	}
	for id, p := range participants {
		st.participants[id] = p
	}
	for _, in := range inputs {
		if !in.Visible || in.Kind != InputCamera {
			continue
		}
		p, ok := st.participants[in.Owner]
		if !ok {
			p = Participant{Identity: in.Owner}
			st.joinOrder = append(st.joinOrder, in.Owner)
		}
		p.Camera = true
		st.participants[in.Owner] = p
	}
	return st
}

// planSlots chooses who is on the tiles of a grid that leaves out exclude.
//
// Candidates are people and participants with a camera on. When they all fit, everyone gets
// a tile: tiles keep their order, newcomers are added at the end. When they don't, maxTiles-1
// tiles hold participants and the last one shows how many have no tile; a participant without
// a tile who speaks takes, in place, the tile of the participant who spoke least recently, at
// most once per dwell (canSwap). swapped reports that a swap happened, and pending that one
// waits for canSwap.
func planSlots(st *planState, exclude string, prev []string, canSwap bool) (slots []string, overflow int, swapped, pending bool) {
	cands := make([]string, 0, len(st.joinOrder))
	isCand := make(map[string]bool, len(st.joinOrder))
	for _, id := range st.joinOrder {
		p, ok := st.participants[id]
		if !ok || id == exclude || !(p.Person || p.Camera) {
			continue
		}
		cands = append(cands, id)
		isCand[id] = true
	}
	// Rank: recent speakers first, then join order.
	rank := make(map[string]int, len(cands))
	for i, id := range cands {
		rank[id] = len(st.speakers) + i
	}
	for i, id := range st.speakers {
		if isCand[id] {
			rank[id] = i
		}
	}
	slots = make([]string, 0, len(cands))
	for _, id := range prev {
		if isCand[id] {
			slots = append(slots, id)
		}
	}
	capacity := len(cands)
	maxTiles := max(st.maxTiles, 2)
	if len(cands) > maxTiles {
		capacity = maxTiles - 1
		overflow = len(cands) - capacity
	}
	for len(slots) > capacity {
		// Fewer tiles than before: drop the lowest ranked.
		worst := 0
		for i, id := range slots {
			if rank[id] > rank[slots[worst]] {
				worst = i
			}
		}
		slots = slices.Delete(slots, worst, worst+1)
	}
	onTile := make(map[string]bool, len(slots))
	for _, id := range slots {
		onTile[id] = true
	}
	// Fill free tiles with the best ranked participants without one (everyone, when all fit).
	rest := make([]string, 0, len(cands))
	for _, id := range cands {
		if !onTile[id] {
			rest = append(rest, id)
		}
	}
	if overflow > 0 {
		slices.SortStableFunc(rest, func(a, b string) int { return rank[a] - rank[b] })
	}
	for len(slots) < capacity && len(rest) > 0 {
		slots = append(slots, rest[0])
		onTile[rest[0]] = true
		rest = rest[1:]
	}
	if overflow == 0 || len(rest) == 0 || len(slots) == 0 {
		return slots, overflow, false, false
	}
	// Promotion: the best ranked participant without a tile, if they spoke more recently than
	// someone on a tile, takes the tile of whoever spoke least recently.
	best := rest[0]
	if rank[best] >= len(st.speakers) {
		return slots, overflow, false, false // has not spoken
	}
	worst := 0
	for i, id := range slots {
		if rank[id] > rank[slots[worst]] {
			worst = i
		}
	}
	if rank[best] >= rank[slots[worst]] {
		return slots, overflow, false, false
	}
	if !canSwap {
		return slots, overflow, false, true
	}
	slots[worst] = best
	return slots, overflow, true, false
}

// planGrid places a grid view: the chosen participants, then the "+N" tile.
// A visible screen share, not owned by exclude, fills the picture alone.
func planGrid(st *planState, exclude string, slots []string, overflow int, w, h int) []Tile {
	screen := ""
	cams := make(map[string]string) // owner -> visible camera input, the most recent one
	for _, in := range st.inputs {
		if !in.Visible || (exclude != "" && in.Owner == exclude) {
			continue
		}
		if in.Kind == InputScreen {
			screen = in.ID
			continue
		}
		cams[in.Owner] = in.ID
	}
	if screen != "" {
		var owner string
		for _, in := range st.inputs {
			if in.ID == screen {
				owner = in.Owner
			}
		}
		p := st.participants[owner]
		if p.Identity == "" {
			p.Identity = owner
		}
		return []Tile{{Kind: TileScreen, Rect: Rect{0, 0, w, h}, Identity: owner, Name: p.displayName(), InputID: screen}}
	}
	n := len(slots)
	if overflow > 0 {
		n++
	}
	rects := gridLayout(n, w, h)
	tiles := make([]Tile, 0, n)
	for i, id := range slots {
		p := st.participants[id]
		t := Tile{Kind: TileAvatar, Rect: rects[i], Identity: id, Name: p.displayName()}
		if in := cams[id]; in != "" && p.Camera {
			t.Kind, t.InputID = TileVideo, in
		}
		tiles = append(tiles, t)
	}
	if overflow > 0 {
		tiles = append(tiles, Tile{Kind: TileOverflow, Rect: rects[len(slots)], Overflow: overflow})
	}
	return tiles
}

// gridPlanner keeps one grid view's tile assignment between plans.
type gridPlanner struct {
	slots    []string
	lastSwap time.Time
}

// plan returns the view's tiles, and how long until a deferred promotion is due (0 if none).
func (g *gridPlanner) plan(st *planState, exclude string, w, h int, now time.Time, dwell time.Duration) ([]Tile, time.Duration) {
	canSwap := now.Sub(g.lastSwap) >= dwell
	slots, overflow, swapped, pending := planSlots(st, exclude, g.slots, canSwap)
	g.slots = slots
	var retry time.Duration
	if swapped {
		g.lastSwap = now
	} else if pending {
		retry = dwell - now.Sub(g.lastSwap)
	}
	return planGrid(st, exclude, slots, overflow, w, h), retry
}

// shownIdentities are the participants whose video a set of tiles shows or could show.
func shownIdentities(tiles []Tile, into map[string]bool) {
	for _, t := range tiles {
		if t.Identity != "" {
			into[t.Identity] = true
		}
	}
}

// speakerOrder puts the current speakers first, loudest first, then the earlier order.
func speakerOrder(prev, current []string) []string {
	order := slices.Clone(current)
	for _, s := range prev {
		if !slices.Contains(order, s) {
			order = append(order, s)
		}
	}
	return order
}
