// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sip

import (
	"fmt"
	"sync"
	"testing"

	"github.com/livekit/protocol/livekit"
)

// TestCallStateCloneInfoConcurrent reproduces the data race between the call
// info reader (CloneInfo) and the mutators that run under the CallState lock
// (Update, SetRoomThreadID's goroutine, RecordCallContext). Run with -race.
func TestCallStateCloneInfoConcurrent(t *testing.T) {
	state := NewCallState(NewRPCStateHandler(nil), &livekit.SIPCallInfo{
		CallId:     "SCL_race",
		CallStatus: livekit.SIPCallStatus_SCS_ACTIVE,
	})

	const iterations = 2000
	var writers sync.WaitGroup
	writers.Add(3)
	go func() {
		defer writers.Done()
		for i := 0; i < iterations; i++ {
			state.Update(func(info *livekit.SIPCallInfo) {
				info.RoomName = fmt.Sprintf("room-%d", i)
			})
		}
	}()
	go func() {
		defer writers.Done()
		for i := 0; i < iterations; i++ {
			state.SetRoomThreadID(fmt.Sprintf("AT_%d", i+1))
		}
	}()
	go func() {
		defer writers.Done()
		for i := 0; i < iterations; i++ {
			state.RecordCallContext(func(info *livekit.SIPCallInfo) {
				info.PcapFileLink = fmt.Sprintf("pcap-%d", i)
			})
		}
	}()

	done := make(chan struct{})
	go func() {
		writers.Wait()
		close(done)
	}()

	var readers sync.WaitGroup
	readers.Add(2)
	go func() {
		defer readers.Done()
		for {
			select {
			case <-done:
				return
			default:
				_ = state.CloneInfo()
			}
		}
	}()
	go func() {
		defer readers.Done()
		for {
			select {
			case <-done:
				return
			default:
				_ = state.CloneInfo().GetThreadId()
			}
		}
	}()
	readers.Wait()
}
