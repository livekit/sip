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

package rtcp

import (
	"net"
	"sync"

	"github.com/pion/rtcp"
	"github.com/pion/srtp/v3"
)

// Transport sends and receives RTCP packets on a connection.
// The connection is either a dedicated RTCP port (RTP port + 1, or a=rtcp) or the RTCP side of a Demuxer.
type Transport interface {
	// WriteRTCP sends pkts as one compound packet.
	WriteRTCP(pkts []rtcp.Packet) error
	// ReadRTCP blocks until a valid RTCP packet arrives. Malformed datagrams are skipped.
	ReadRTCP() ([]rtcp.Packet, error)
	Close() error
}

// NewTransport returns a plain (unencrypted) RTCP transport.
func NewTransport(conn net.Conn) Transport {
	return &udpTransport{conn: conn, rbuf: make([]byte, maxPacketSize)}
}

type udpTransport struct {
	conn net.Conn
	wmu  sync.Mutex
	rbuf []byte
}

func (t *udpTransport) WriteRTCP(pkts []rtcp.Packet) error {
	b, err := rtcp.Marshal(pkts)
	if err != nil {
		return err
	}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	_, err = t.conn.Write(b)
	return err
}

func (t *udpTransport) ReadRTCP() ([]rtcp.Packet, error) {
	for {
		n, err := t.conn.Read(t.rbuf)
		if err != nil {
			return nil, err
		}
		if n >= maxPacketSize || !IsRTCP(t.rbuf[:n]) {
			continue
		}
		pkts, err := Unmarshal(t.rbuf[:n])
		if err != nil {
			continue
		}
		return pkts, nil
	}
}

func (t *udpTransport) Close() error { return t.conn.Close() }

// NewSRTCPTransport returns an SRTCP transport (RFC 3711) using the SDES-negotiated keys of the m-line.
func NewSRTCPTransport(conn net.Conn, conf *srtp.Config) (Transport, error) {
	local, err := srtp.CreateContext(conf.Keys.LocalMasterKey, conf.Keys.LocalMasterSalt, conf.Profile, conf.LocalOptions...)
	if err != nil {
		return nil, err
	}
	remoteOpts := append([]srtp.ContextOption{srtp.SRTCPReplayProtection(64)}, conf.RemoteOptions...)
	remote, err := srtp.CreateContext(conf.Keys.RemoteMasterKey, conf.Keys.RemoteMasterSalt, conf.Profile, remoteOpts...)
	if err != nil {
		return nil, err
	}
	return &srtcpTransport{
		conn:   conn,
		local:  local,
		remote: remote,
		rbuf:   make([]byte, maxPacketSize),
	}, nil
}

type srtcpTransport struct {
	conn net.Conn

	wmu   sync.Mutex
	local *srtp.Context
	wbuf  []byte

	remote *srtp.Context
	rbuf   []byte
	dbuf   []byte
}

func (t *srtcpTransport) WriteRTCP(pkts []rtcp.Packet) error {
	b, err := rtcp.Marshal(pkts)
	if err != nil {
		return err
	}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	t.wbuf, err = t.local.EncryptRTCP(t.wbuf[:0], b, nil)
	if err != nil {
		return err
	}
	_, err = t.conn.Write(t.wbuf)
	return err
}

func (t *srtcpTransport) ReadRTCP() ([]rtcp.Packet, error) {
	for {
		n, err := t.conn.Read(t.rbuf)
		if err != nil {
			return nil, err
		}
		if n >= maxPacketSize || !IsRTCP(t.rbuf[:n]) {
			continue
		}
		t.dbuf, err = t.remote.DecryptRTCP(t.dbuf[:0], t.rbuf[:n], nil)
		if err != nil {
			continue // bad auth tag, replay, or wrong keys
		}
		pkts, err := Unmarshal(t.dbuf)
		if err != nil {
			continue
		}
		return pkts, nil
	}
}

func (t *srtcpTransport) Close() error { return t.conn.Close() }
