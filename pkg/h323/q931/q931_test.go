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

package q931

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEncode(t *testing.T) {
	m := &Message{Type: ReleaseComplete, CallRef: 0x1234, FromDestination: true}
	m.SetCause(CauseNormalClearing)
	m.UserUser = []byte{0xaa, 0xbb}
	// 08 02 9234 5a | cause 08 02 80 90 | user-user 7e 0003 05 aabb
	require.Equal(t, "080292345a080280907e000305aabb", hex.EncodeToString(m.Encode()))

	d, err := Decode(m.Encode())
	require.NoError(t, err)
	require.Equal(t, ReleaseComplete, d.Type)
	require.EqualValues(t, 0x1234, d.CallRef)
	require.True(t, d.FromDestination)
	c, ok := d.Cause()
	require.True(t, ok)
	require.EqualValues(t, CauseNormalClearing, c)
	require.Equal(t, []byte{0xaa, 0xbb}, d.UserUser)
}

func TestIEOrderAndDisplay(t *testing.T) {
	m := &Message{Type: Setup, CallRef: 7}
	m.UserUser = []byte{1}
	m.SetPartyNumber(IECalledParty, "1001")
	m.SetDisplay("Room A")
	m.Set(IEBearerCapability, []byte{0x80, 0x90, 0xa5})
	m.Set(0xa1, nil) // single-octet IE (sending complete)
	enc := m.Encode()
	d, err := Decode(enc)
	require.NoError(t, err)
	var ids []byte
	for _, ie := range d.IEs {
		ids = append(ids, ie.ID)
	}
	require.Equal(t, []byte{IEBearerCapability, IEDisplay, IECalledParty, 0xa1}, ids)
	require.Equal(t, "Room A", d.Display())
	require.Equal(t, "1001", d.PartyNumber(IECalledParty))
	require.False(t, d.FromDestination)
}

func TestDecodeMalformed(t *testing.T) {
	for _, b := range [][]byte{nil, {0x08}, {0x09, 0x02, 0, 1, 5}, {0x08, 0x02, 0, 1, 5, 0x7e, 0x00, 0x09, 0x05}, {0x08, 0x02, 0, 1, 5, 0x28, 0x05, 'a'}} {
		_, err := Decode(b)
		require.Error(t, err, hex.EncodeToString(b))
	}
}

func TestTPKT(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, WriteTPKT(&buf, []byte{}))     // keepalive
	require.NoError(t, WriteTPKT(&buf, []byte{1, 2})) // too short: skipped too
	require.NoError(t, WriteTPKT(&buf, []byte("hello world")))
	require.Equal(t, []byte{3, 0, 0, 4}, buf.Bytes()[:4])
	p, err := ReadTPKT(&buf)
	require.NoError(t, err)
	require.Equal(t, "hello world", string(p))

	_, err = ReadTPKT(bytes.NewReader([]byte{4, 0, 0, 8, 1, 2, 3, 4}))
	require.Error(t, err)
}

func TestReadH245(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, WriteTPKT(&buf, nil))                // keepalive
	require.NoError(t, WriteTPKT(&buf, []byte{0x20, 0x80})) // MSDAck: two octets
	p, err := ReadH245(&buf)
	require.NoError(t, err)
	require.Equal(t, []byte{0x20, 0x80}, p)
}
