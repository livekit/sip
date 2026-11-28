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

package h245

import "net/netip"

// Fast Start (H.323 §8.1.7): the caller proposes logical channels in its Setup, as encoded
// OpenLogicalChannels, and the called endpoint accepts one per direction in its answer, so media
// flows without an H.245 exchange. Shapes follow h323plus (H323Connection::OnReceivedFastStart,
// SendFastStartAcknowledge, BuildFastStartList).
//
// From the caller's point of view, each codec is proposed twice:
//   - caller → us: forward parameters with the codec and the caller's RTCP address; we answer
//     with the same channel, adding where to send RTP to us;
//   - us → caller: forward nullData/none, reverse parameters with the codec and the caller's
//     RTP/RTCP addresses; we answer with a channel number of ours and our RTCP address.

// AudioSession is the RTP session ID of audio.
const AudioSession = 1

// Preferred is the order in which we pick codecs.
var Preferred = []AudioCodec{G722_64k, G711Ulaw64k, G711Alaw64k}

// FastStart is the channel pair chosen from a caller's proposals.
type FastStart struct {
	Codec AudioCodec
	// Frames is the largest packet the caller receives, in ms (its reverse proposal).
	Frames int
	// Receive is the proposal for media from the caller to us.
	Receive *OpenLogicalChannel
	// Send is the proposal for media from us to the caller.
	Send *OpenLogicalChannel
	// RemoteRTP and RemoteRTCP are where the caller receives.
	RemoteRTP  netip.AddrPort
	RemoteRTCP netip.AddrPort
}

// ParseFastStart decodes a Setup's fastStart elements, dropping those we cannot decode (video,
// data). It returns the number dropped.
func ParseFastStart(elems [][]byte) ([]*OpenLogicalChannel, int) {
	var out []*OpenLogicalChannel
	dropped := 0
	for _, e := range elems {
		olc, err := DecodeOpenLogicalChannel(e)
		if err != nil {
			dropped++
			continue
		}
		out = append(out, olc)
	}
	return out, dropped
}

func isReceiveProposal(o *OpenLogicalChannel) bool {
	return o.Reverse == nil && o.Forward.Audio != nil && o.ForwardParams != nil
}

func isSendProposal(o *OpenLogicalChannel) bool {
	return o.Forward.Null && o.Reverse != nil && o.Reverse.Audio != nil &&
		o.ReverseParams != nil && o.ReverseParams.MediaChannel.IsValid()
}

// SelectFastStart picks the most preferred codec proposed in both directions.
func SelectFastStart(olcs []*OpenLogicalChannel, prefer []AudioCodec) (*FastStart, bool) {
	for _, codec := range prefer {
		var recv, send *OpenLogicalChannel
		for _, o := range olcs {
			if recv == nil && isReceiveProposal(o) && o.Forward.Audio.Codec == codec {
				recv = o
			}
			if send == nil && isSendProposal(o) && o.Reverse.Audio.Codec == codec {
				send = o
			}
		}
		if recv != nil && send != nil {
			return &FastStart{
				Codec:      codec,
				Frames:     send.Reverse.Audio.Frames,
				Receive:    recv,
				Send:       send,
				RemoteRTP:  send.ReverseParams.MediaChannel,
				RemoteRTCP: send.ReverseParams.MediaControlChannel,
			}, true
		}
	}
	return nil, false
}

func sessionOf(p *ChannelParams) int {
	if p == nil || p.SessionID == 0 {
		return AudioSession
	}
	return p.SessionID
}

// Answer returns the fast start elements accepting the chosen channels: our receive channel
// with where to send us RTP and RTCP, and our transmit channel (numbered sendChannel) with our
// RTCP address.
func (f *FastStart) Answer(localRTP, localRTCP netip.AddrPort, sendChannel uint16) [][]byte {
	recvAudio := *f.Receive.Forward.Audio
	recv := &OpenLogicalChannel{
		Channel: f.Receive.Channel,
		Forward: DataType{Audio: &recvAudio},
		ForwardParams: &ChannelParams{
			SessionID:           sessionOf(f.Receive.ForwardParams),
			MediaChannel:        localRTP,
			MediaControlChannel: localRTCP,
		},
	}
	sendAudio := *f.Send.Reverse.Audio
	send := &OpenLogicalChannel{
		Channel: sendChannel,
		Forward: DataType{Null: true},
		Reverse: &DataType{Audio: &sendAudio},
		ReverseParams: &ChannelParams{
			SessionID:           sessionOf(f.Send.ReverseParams),
			MediaControlChannel: localRTCP,
			SilenceSuppression:  true,
		},
	}
	return [][]byte{recv.Encode(), send.Encode()}
}

// Offer returns a caller's fast start proposals for codecs: for each, a channel for media to the
// called endpoint and one for media from it to localRTP. Channel numbers start at first.
func Offer(codecs []Audio, localRTP, localRTCP netip.AddrPort, first uint16) [][]byte {
	var out [][]byte
	ch := first
	for _, a := range codecs {
		a := a
		toThem := &OpenLogicalChannel{
			Channel:       ch,
			Forward:       DataType{Audio: &a},
			ForwardParams: &ChannelParams{SessionID: AudioSession, MediaControlChannel: localRTCP, SilenceSuppression: true},
		}
		fromThem := &OpenLogicalChannel{
			Channel:       ch + 1,
			Forward:       DataType{Null: true},
			Reverse:       &DataType{Audio: &a},
			ReverseParams: &ChannelParams{SessionID: AudioSession, MediaChannel: localRTP, MediaControlChannel: localRTCP},
		}
		out = append(out, toThem.Encode(), fromThem.Encode())
		ch += 2
	}
	return out
}

// Accepted reads a called endpoint's fast start answer, from the caller's side: the codec and
// where to send media.
func Accepted(elems [][]byte) (codec AudioCodec, remoteRTP netip.AddrPort, ok bool) {
	olcs, _ := ParseFastStart(elems)
	for _, o := range olcs {
		if o.Forward.Audio != nil && o.ForwardParams != nil && o.ForwardParams.MediaChannel.IsValid() {
			return o.Forward.Audio.Codec, o.ForwardParams.MediaChannel, true
		}
	}
	return 0, netip.AddrPort{}, false
}
