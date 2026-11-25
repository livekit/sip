# Vendored livekit/media-sdk

This is a fork of `github.com/livekit/media-sdk`, wired in through a `replace` in the root `go.mod`.

- Upstream base: `v0.1.2-0.20261113224556-6af80a081262`
- Why: SIP video support needs multi-m-line SDP, video codecs and RTCP, which upstream doesn't have.

## Local changes
- `sdp`: the answer keeps every offered m-line, in order. Anything we don't support (video, slides, BFCP, application) is rejected with port 0, per RFC 3264 §6.
  - Added `GetAudioIndex`, `RejectMedia`, `AnswerMediaLines`, and `Description.AudioIndex`.
  - Tests: `sdp/offer_mlines_test.go`.
  - `WithExtraMedia` appends m-lines (such as `m=video`) to an offer.
  - `WithMediaAnswerer` lets the caller accept offered non-audio m-lines. Anything not accepted gets port 0.
- `rtcp` (new package): RTCP for SIP media legs.
  - `Demuxer`: splits one socket into RTP and RTCP connections, for `a=rtcp-mux` (RFC 5761).
  - `NewTransport` / `NewSRTCPTransport`: plain RTCP or SRTCP (RFC 3711), keyed from the m-line's SDES config.
  - `Session`:
    - periodic SR/RR plus SDES CNAME, with RFC 3550 loss, jitter and LSR/DLSR, and BYE on close;
    - `RequestKeyframe` with PLI (RFC 4585) or FIR (RFC 5104, incrementing sequence number), rate-limited per source;
    - incoming PLI/FIR/NACK/REMB/RR/BYE dispatched to handlers;
    - TMMBR answered with TMMBN.
  - `TMMB`: TMMBR/TMMBN encoding and decoding, which pion/rtcp lacks.
  - Tests: `rtcp/rtcp_test.go`.

Keep these changes upstream-shaped, so they can be proposed back to livekit/media-sdk.
