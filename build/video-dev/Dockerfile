# Copyright 2026 LiveKit, Inc.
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

# Development image for building and testing SIP video composition (build tag "gst").
# Same base as build/sip/Dockerfile, plus GStreamer.
#
#   docker build -t livekit-sip-video-dev build/video-dev
#   docker run --rm -v "$PWD":/src -v livekit-sip-gomod:/go/pkg/mod -w /src \
#     livekit-sip-video-dev go test -tags gst ./pkg/videomix/...
ARG GOVERSION=1.26
FROM golang:$GOVERSION

RUN apt-get update && apt-get install -y --no-install-recommends \
      pkg-config libopus-dev libopusfile-dev libsoxr-dev \
      libgstreamer1.0-dev libgstreamer-plugins-base1.0-dev \
      gstreamer1.0-plugins-base gstreamer1.0-plugins-good \
      gstreamer1.0-plugins-bad gstreamer1.0-plugins-ugly \
      gstreamer1.0-libav gstreamer1.0-tools \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src
