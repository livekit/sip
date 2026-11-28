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

package call

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/logger"

	"github.com/livekit/sip/pkg/h323/h245"
)

func TestUndecodableOLCRefusedOnItsChannel(t *testing.T) {
	s := newH245Session(logger.GetLogger(), false)
	out := s.handle([]*h245.Message{{Kind: h245.Request, Type: h245.ReqOLC, Channel: 7}})
	require.Len(t, out, 1)
	ms, err := h245.Decode(out[0])
	require.NoError(t, err)
	require.Equal(t, h245.RespOLCReject, ms[0].Type)
	require.EqualValues(t, 7, ms[0].OLCReject.Channel)
}
