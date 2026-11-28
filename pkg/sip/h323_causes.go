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
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/h323/q931"
)

// How call outcomes cross between H.323 (Q.850 causes) and SIP (status codes), for extension
// calls that mix them. See also callerStatusFor (pbx.go), which merges the callee devices'
// statuses into the caller's.

// sipStatusForCause maps the Q.850 cause an endpoint gave to a SIP status.
func sipStatusForCause(cause byte) int {
	switch cause {
	case q931.CauseUserBusy:
		return 486
	case 18, q931.CauseNoAnswer:
		return 480
	case q931.CauseCallRejected:
		return 603
	case q931.CauseUnallocatedNumber, q931.CauseNoRouteToDest:
		return 404
	}
	return 480
}

// causeForStatus is the Q.850 cause telling the H.323 caller why the callee did not answer.
func causeForStatus(status sip.StatusCode) byte {
	switch status {
	case sip.StatusBusyHere, 600, 603:
		return q931.CauseUserBusy
	case sip.StatusNotFound:
		return q931.CauseUnallocatedNumber
	case sip.StatusTemporarilyUnavailable, sip.StatusRequestTimeout:
		return q931.CauseNoAnswer
	}
	return q931.CauseNormalUnspecified
}
