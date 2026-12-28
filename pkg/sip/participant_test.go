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

package sip

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
)

func TestRoomCloseEnding(t *testing.T) {
	term, reason := RoomCloseEnding(livekit.DisconnectReason_ROOM_DELETED)
	require.Equal(t, terminationFromRoomDisconnect(livekit.DisconnectReason_ROOM_DELETED), term)
	require.Equal(t, livekit.DisconnectReason_ROOM_DELETED, reason)

	// A close without a reason is reported as a hangup of the room side.
	_, reason = RoomCloseEnding(livekit.DisconnectReason_UNKNOWN_REASON)
	require.Equal(t, livekit.DisconnectReason_CLIENT_INITIATED, reason)
}
