# Copyright 2023 LiveKit, Inc.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

ARG GOVERSION=1.26

FROM golang:$GOVERSION AS builder

ARG TARGETPLATFORM
ARG VERSION=0.0.0-dev
# ENABLE_VIDEO_COMPOSITE=1 builds composed (grid) SIP video with GStreamer (build tag "gst").
# Without it, SIP video forwards the active speaker without transcoding.
ARG ENABLE_VIDEO_COMPOSITE=0

WORKDIR /workspace

# install libopus
RUN apt-get update && apt-get install -y pkg-config libopus-dev libopusfile-dev libsoxr-dev && \
    if [ "$ENABLE_VIDEO_COMPOSITE" = "1" ]; then \
      apt-get install -y libgstreamer1.0-dev libgstreamer-plugins-base1.0-dev; \
    fi

# download go modules
COPY go.mod .
COPY go.sum .
# vendored media-sdk fork (go.mod replace)
COPY third_party/ third_party/
RUN go mod download

# copy source
COPY cmd/ cmd/
COPY pkg/ pkg/
COPY version/ version/

# build
RUN if [ "$TARGETPLATFORM" = "linux/arm64" ]; then GOARCH=arm64; else GOARCH=amd64; fi && \
    TAGS=""; if [ "$ENABLE_VIDEO_COMPOSITE" = "1" ]; then TAGS="gst"; fi && \
    CGO_ENABLED=1 GOOS=linux GOARCH=${GOARCH} GO111MODULE=on go build -a -tags "${TAGS}" \
    -ldflags "-X github.com/livekit/sip/version.Version=${VERSION}" \
    -o livekit-sip ./cmd/livekit-sip

FROM debian:trixie-slim

ARG ENABLE_VIDEO_COMPOSITE=0

# install wget for health check
# With composed video: compositor and codecs (base, good), VA-API (bad), x264 (ugly), libav decoders.
RUN apt-get update && \
    apt-get install -y libopus0 libopusfile0 libsoxr0 ca-certificates && \
    if [ "$ENABLE_VIDEO_COMPOSITE" = "1" ]; then \
      apt-get install -y --no-install-recommends gstreamer1.0-plugins-base gstreamer1.0-plugins-good \
        gstreamer1.0-plugins-bad gstreamer1.0-plugins-ugly gstreamer1.0-libav; \
    fi && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/*

# copy binary
COPY --from=builder /workspace/livekit-sip /bin/

WORKDIR /sip

# run
ENTRYPOINT ["livekit-sip", "--config=/sip/config.yaml"]
