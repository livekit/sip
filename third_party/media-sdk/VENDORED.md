# Vendored livekit/media-sdk

This is a fork of `github.com/livekit/media-sdk`, wired in through a `replace` in the root `go.mod`.

- Upstream base: `v0.1.2-0.20261113224556-6af80a081262`
- Why: SIP video support needs multi-m-line SDP, video codecs and RTCP, which upstream doesn't have.

## Local changes
- `sdp`: the answer keeps every offered m-line, in order. Anything we don't support (video, slides, BFCP, application) is rejected with port 0, per RFC 3264 §6.
  - Added `GetAudioIndex`, `RejectMedia`, `AnswerMediaLines`, and `Description.AudioIndex`.
  - Tests: `sdp/offer_mlines_test.go`.

Keep these changes upstream-shaped, so they can be proposed back to livekit/media-sdk.
