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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// room is a test room for the grid planner.
type room struct {
	participants map[string]Participant
	join         []string
	speakers     []string
	inputs       []layoutInput
	maxTiles     int
}

func newRoom(maxTiles int) *room {
	return &room{participants: make(map[string]Participant), maxTiles: maxTiles}
}

func (r *room) person(id, name string) *room {
	r.participants[id] = Participant{Identity: id, Name: name, Person: true}
	r.join = append(r.join, id)
	return r
}

func (r *room) camera(id, owner string) *room {
	r.inputs = append(r.inputs, layoutInput{ID: id, Owner: owner, Kind: InputCamera, Visible: true})
	return r
}

func (r *room) speak(ids ...string) *room {
	r.speakers = speakerOrder(r.speakers, ids)
	return r
}

func (r *room) state() *planState {
	return newPlanState(r.participants, r.join, r.speakers, r.inputs, r.maxTiles)
}

func identities(tiles []Tile) []string {
	var out []string
	for _, t := range tiles {
		switch t.Kind {
		case TileOverflow:
			out = append(out, fmt.Sprintf("+%d", t.Overflow))
		default:
			out = append(out, t.Identity)
		}
	}
	return out
}

func TestPlanGridCameraOffAndNames(t *testing.T) {
	r := newRoom(9).person("poly", "Poly Studio").person("alice", "Alice Smith").person("bob", "")
	r.camera("TR_alice", "alice")
	// An agent: a tile only with its camera on.
	r.participants["agent"] = Participant{Identity: "agent", Name: "Assistant"}
	r.join = append(r.join, "agent")

	var g gridPlanner
	tiles, retry := g.plan(r.state(), "poly", 1280, 720, time.Now(), time.Second)
	assert.Zero(t, retry)
	require.Equal(t, []string{"alice", "bob"}, identities(tiles), "the call's own participant and the agent have no tile")
	assert.Equal(t, Tile{Kind: TileVideo, Rect: gridLayout(2, 1280, 720)[0], Identity: "alice", Name: "Alice Smith", InputID: "TR_alice"}, tiles[0])
	assert.Equal(t, TileAvatar, tiles[1].Kind, "camera off: initials")
	assert.Equal(t, "bob", tiles[1].Name, "no name: the identity")

	// The agent turns its camera on: it gets a tile.
	r.camera("TR_agent", "agent")
	tiles, _ = g.plan(r.state(), "poly", 1280, 720, time.Now(), time.Second)
	assert.Equal(t, []string{"alice", "bob", "agent"}, identities(tiles))
	assert.Equal(t, TileVideo, tiles[2].Kind)

	// Alice turns her camera off: same tile, now initials.
	r.inputs[0].Visible = false
	tiles, _ = g.plan(r.state(), "poly", 1280, 720, time.Now(), time.Second)
	assert.Equal(t, []string{"alice", "bob", "agent"}, identities(tiles))
	assert.Equal(t, TileAvatar, tiles[0].Kind)
	assert.Empty(t, tiles[0].InputID)
}

func TestPlanGridUnknownCameraOwner(t *testing.T) {
	// A camera whose owner the hub has not reported yet is still shown.
	r := newRoom(9).camera("TR_x", "x")
	var g gridPlanner
	tiles, _ := g.plan(r.state(), "", 1280, 720, time.Now(), time.Second)
	require.Len(t, tiles, 1)
	assert.Equal(t, Tile{Kind: TileVideo, Rect: Rect{0, 0, 1280, 720}, Identity: "x", Name: "x", InputID: "TR_x"}, tiles[0])
}

func TestPlanGridOverflowAndPromotion(t *testing.T) {
	r := newRoom(4).person("self", "Me")
	for i := 1; i <= 6; i++ {
		r.person(fmt.Sprintf("p%d", i), fmt.Sprintf("Person %d", i))
	}
	now := time.Unix(1000, 0)
	dwell := 2 * time.Second
	var g gridPlanner

	// 6 others, 4 tiles: 3 people and "+3".
	tiles, _ := g.plan(r.state(), "self", 1280, 720, now, dwell)
	assert.Equal(t, []string{"p1", "p2", "p3", "+3"}, identities(tiles))
	assert.Equal(t, gridLayout(4, 1280, 720)[3], tiles[3].Rect)

	// p5 speaks: they take, in place, the tile of whoever spoke least recently (nobody: the last joined).
	r.speak("p5")
	tiles, retry := g.plan(r.state(), "self", 1280, 720, now, dwell)
	assert.Zero(t, retry)
	assert.Equal(t, []string{"p1", "p2", "p5", "+3"}, identities(tiles), "other tiles don't move")

	// p6 speaks right away: deferred until the dwell is over.
	now = now.Add(500 * time.Millisecond)
	r.speak("p6")
	tiles, retry = g.plan(r.state(), "self", 1280, 720, now, dwell)
	assert.Equal(t, []string{"p1", "p2", "p5", "+3"}, identities(tiles))
	assert.Equal(t, 1500*time.Millisecond, retry)

	now = now.Add(retry)
	tiles, _ = g.plan(r.state(), "self", 1280, 720, now, dwell)
	assert.Equal(t, []string{"p1", "p6", "p5", "+3"}, identities(tiles), "p2 spoke least recently among those shown")

	// Someone on a tile speaking changes nothing.
	now = now.Add(time.Hour)
	r.speak("p1")
	tiles, _ = g.plan(r.state(), "self", 1280, 720, now, dwell)
	assert.Equal(t, []string{"p1", "p6", "p5", "+3"}, identities(tiles))

	// Two leave: 4 others fit in 4 tiles, no "+N"; the free tile is filled, nothing moves.
	for _, id := range []string{"p3", "p4"} {
		delete(r.participants, id)
		r.join = removeString(r.join, id)
	}
	tiles, _ = g.plan(r.state(), "self", 1280, 720, now, dwell)
	assert.Equal(t, []string{"p1", "p6", "p5", "p2"}, identities(tiles))

	// A third leaves on a tile: the others keep their order.
	delete(r.participants, "p6")
	r.join = removeString(r.join, "p6")
	tiles, _ = g.plan(r.state(), "self", 1280, 720, now, dwell)
	assert.Equal(t, []string{"p1", "p5", "p2"}, identities(tiles))
}

func TestPlanGridNewcomersWhenAllFit(t *testing.T) {
	r := newRoom(9).person("a", "A").person("b", "B")
	var g gridPlanner
	now := time.Now()
	tiles, _ := g.plan(r.state(), "", 1280, 720, now, time.Second)
	assert.Equal(t, []string{"a", "b"}, identities(tiles))
	r.speak("b")
	r.person("c", "C")
	tiles, _ = g.plan(r.state(), "", 1280, 720, now, time.Second)
	assert.Equal(t, []string{"a", "b", "c"}, identities(tiles), "speaking doesn't reorder a grid that fits")
}

func TestPlanGridScreenShare(t *testing.T) {
	r := newRoom(9).person("poly", "Poly").person("alice", "Alice").camera("TR_alice", "alice")
	r.inputs = append(r.inputs, layoutInput{ID: "TR_share", Owner: "alice", Kind: InputScreen, Visible: true})
	var g gridPlanner
	tiles, _ := g.plan(r.state(), "poly", 1280, 720, time.Now(), time.Second)
	assert.Equal(t, []Tile{{Kind: TileScreen, Rect: Rect{0, 0, 1280, 720}, Identity: "alice", Name: "Alice", InputID: "TR_share"}}, tiles)

	shown := make(map[string]bool)
	shownIdentities(tiles, shown)
	assert.Equal(t, map[string]bool{"alice": true}, shown)

	// The call's own share is not shown back to it.
	tiles, _ = g.plan(r.state(), "alice", 1280, 720, time.Now(), time.Second)
	assert.Equal(t, []string{"poly"}, identities(tiles))
}

func TestPlanGridShrinkingLimit(t *testing.T) {
	// From 9 people fitting in 9 tiles to 10: 8 people and "+2"; the lowest ranked leave.
	r := newRoom(9)
	for i := 1; i <= 9; i++ {
		r.person(fmt.Sprintf("p%d", i), "")
	}
	var g gridPlanner
	now := time.Now()
	g.plan(r.state(), "", 1280, 720, now, time.Second)
	r.speak("p9")
	r.person("p10", "")
	tiles, _ := g.plan(r.state(), "", 1280, 720, now, time.Second)
	assert.Equal(t, []string{"p1", "p2", "p3", "p4", "p5", "p6", "p7", "p9", "+2"}, identities(tiles),
		"p8 has not spoken and joined after the others")
}

func removeString(s []string, v string) []string {
	out := s[:0]
	for _, x := range s {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}
