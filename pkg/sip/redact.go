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

import "strings"

func redactUser(user string) string {
	r := []rune(user)
	switch {
	case len(r) == 0:
		return ""
	case len(r) <= 4:
		return "***"
	}
	return "***" + string(r[len(r)-4:])
}

func redactSDP(body []byte) string {
	lines := strings.Split(string(body), "\n")
	for i, line := range lines {
		l, cr := strings.CutSuffix(line, "\r")
		if j := strings.Index(l, "inline:"); j >= 0 {
			l = l[:j] + "inline:***"
		} else if strings.HasPrefix(l, "a=ice-pwd:") {
			l = "a=ice-pwd:***"
		} else if strings.HasPrefix(l, "p=") {
			l = "p=***"
		}
		if cr {
			l += "\r"
		}
		lines[i] = l
	}
	return strings.Join(lines, "\n")
}
