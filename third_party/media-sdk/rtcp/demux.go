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

// Package rtcp implements RTCP for SIP media legs: RTP/RTCP demultiplexing (RFC 5761),
// sender and receiver reports (RFC 3550), and codec control feedback (RFC 4585, RFC 5104).
package rtcp

import (
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// IsRTCP reports whether b looks like an RTCP packet rather than RTP (RFC 5761 §4).
// RTCP packet types 192-223 occupy the second byte, where RTP keeps the marker bit and payload type.
func IsRTCP(b []byte) bool {
	if len(b) < 8 || b[0]>>6 != 2 {
		return false
	}
	pt := b[1]
	return pt >= 192 && pt <= 223
}

const (
	maxPacketSize = 1500 + 1 // larger than MTU to detect oversized packets
	demuxQueue    = 128
)

var bufPool = sync.Pool{New: func() any { b := make([]byte, maxPacketSize); return &b }}

// Demuxer splits a single connection carrying both RTP and RTCP (a=rtcp-mux) into two connections.
// Writes on either side go straight to the underlying connection.
// The underlying connection is closed once both sides are closed.
type Demuxer struct {
	conn       net.Conn
	rtp, rtcp  *demuxConn
	mu         sync.Mutex
	openSides  int
	closedOnce sync.Once
	done       chan struct{}
}

// NewDemuxer starts reading conn and routing packets to the RTP and RTCP sides.
func NewDemuxer(conn net.Conn) *Demuxer {
	d := &Demuxer{conn: conn, openSides: 2, done: make(chan struct{})}
	d.rtp = newDemuxConn(d)
	d.rtcp = newDemuxConn(d)
	go d.readLoop()
	return d
}

// RTP returns the connection that receives RTP packets.
func (d *Demuxer) RTP() net.Conn { return d.rtp }

// RTCP returns the connection that receives RTCP packets.
func (d *Demuxer) RTCP() net.Conn { return d.rtcp }

// Close closes both sides and the underlying connection.
func (d *Demuxer) Close() error {
	var err error
	d.closedOnce.Do(func() {
		close(d.done)
		err = d.conn.Close()
	})
	return err
}

func (d *Demuxer) sideClosed() {
	d.mu.Lock()
	d.openSides--
	last := d.openSides == 0
	d.mu.Unlock()
	if last {
		_ = d.Close()
	}
}

func (d *Demuxer) readLoop() {
	defer d.Close()
	for {
		bp := bufPool.Get().(*[]byte)
		n, err := d.conn.Read(*bp)
		if err != nil {
			bufPool.Put(bp)
			d.rtp.fail(err)
			d.rtcp.fail(err)
			return
		}
		if n >= maxPacketSize {
			bufPool.Put(bp)
			continue // oversized, drop
		}
		dst := d.rtp
		if IsRTCP((*bp)[:n]) {
			dst = d.rtcp
		}
		dst.push(bp, n)
	}
}

type packet struct {
	buf *[]byte
	n   int
}

type demuxConn struct {
	d     *Demuxer
	queue chan packet

	mu       sync.Mutex
	err      error
	deadline time.Time
	closed   chan struct{}
	once     sync.Once
}

func newDemuxConn(d *Demuxer) *demuxConn {
	return &demuxConn{d: d, queue: make(chan packet, demuxQueue), closed: make(chan struct{})}
}

func (c *demuxConn) push(bp *[]byte, n int) {
	select {
	case <-c.closed:
		bufPool.Put(bp)
	case c.queue <- packet{buf: bp, n: n}:
	default:
		bufPool.Put(bp) // reader is behind; drop like a full socket buffer would
	}
}

func (c *demuxConn) fail(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.mu.Unlock()
	c.once.Do(func() { close(c.closed) })
}

func (c *demuxConn) Read(b []byte) (int, error) {
	c.mu.Lock()
	deadline := c.deadline
	c.mu.Unlock()

	var timeout <-chan time.Time
	if !deadline.IsZero() {
		d := time.Until(deadline)
		if d <= 0 {
			return 0, os.ErrDeadlineExceeded
		}
		t := time.NewTimer(d)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case p := <-c.queue:
		n := copy(b, (*p.buf)[:p.n])
		bufPool.Put(p.buf)
		return n, nil
	case <-c.closed:
		// Drain whatever is still queued before reporting the error.
		select {
		case p := <-c.queue:
			n := copy(b, (*p.buf)[:p.n])
			bufPool.Put(p.buf)
			return n, nil
		default:
		}
		c.mu.Lock()
		err := c.err
		c.mu.Unlock()
		if err == nil {
			err = io.EOF
		}
		return 0, err
	case <-timeout:
		return 0, os.ErrDeadlineExceeded
	}
}

func (c *demuxConn) Write(b []byte) (int, error) { return c.d.conn.Write(b) }

func (c *demuxConn) Close() error {
	closedNow := false
	c.once.Do(func() {
		closedNow = true
		c.mu.Lock()
		if c.err == nil {
			c.err = net.ErrClosed
		}
		c.mu.Unlock()
		close(c.closed)
	})
	if closedNow {
		c.d.sideClosed()
	}
	return nil
}

func (c *demuxConn) LocalAddr() net.Addr  { return c.d.conn.LocalAddr() }
func (c *demuxConn) RemoteAddr() net.Addr { return c.d.conn.RemoteAddr() }

func (c *demuxConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}

func (c *demuxConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

func (c *demuxConn) SetWriteDeadline(t time.Time) error { return c.d.conn.SetWriteDeadline(t) }
