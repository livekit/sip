# SIP Video: Build, Configure and Deploy

This guide covers deploying LiveKit SIP with video support, as a Docker container or a Kubernetes pod.
It describes what the branch `sip-video/sdp-mline-answer` adds, every new configuration option,
the network setup video needs, and how to check that it works.

Contents:

1. [What this branch adds](#1-what-this-branch-adds)
2. [Choosing a build](#2-choosing-a-build)
3. [Building the image](#3-building-the-image)
4. [Configuration](#4-configuration)
5. [Network and ports](#5-network-and-ports)
6. [LiveKit side requirements](#6-livekit-side-requirements)
7. [Running with Docker](#7-running-with-docker)
8. [Running on Kubernetes](#8-running-on-kubernetes)
9. [Hardware acceleration](#9-hardware-acceleration)
10. [Sizing](#10-sizing)
11. [Checking that it works](#11-checking-that-it-works)
12. [SIP registrar and extension calls](#12-sip-registrar-and-extension-calls)
13. [Known limitations](#13-known-limitations)

---

## 1. What this branch adds

Video is **off by default**. With it off, the service behaves as before: the SDP it sends is byte-for-byte what
it sent before, and no extra ports are opened.

| Commit | What it does |
|---|---|
| `144c3aa` | Vendors `livekit/media-sdk` into `third_party/media-sdk` (wired in with a `go.mod` `replace`). SDP answers now keep every offered m-line in order, and reject unsupported streams with port 0 (RFC 3264). This fixes audio-only calls from Cisco and Poly endpoints that offer video, slides and BFCP. |
| `5f87ca4` | New `rtcp` package: RTP/RTCP on one port (`rtcp-mux`) or separate ports, SRTCP, sender/receiver reports, PLI and FIR keyframe requests, and TMMBR/TMMBN bandwidth limits. |
| `7a4eadc` | H.264 video negotiation. The SIP endpoint's camera is published into the room **without transcoding**, and keyframe requests travel both ways. |
| `0fcbeac` | The **active speaker's** video is forwarded to the SIP endpoint, also without transcoding. Switches happen at keyframes, with continuous sequence numbers and timestamps. |
| `306da7d` | Correct re-INVITE answers, so video can be added, held or removed mid-call. Adds SIP INFO `picture_fast_update` (RFC 5168) in both directions. |
| `f4cf87b` | `pkg/videomix`: a GStreamer engine that composes the room's cameras into one **grid**. It is shared per room, and encodes once per group of similar endpoints. |
| `fb4edd6` | Fix for a crash that was already on `main`: concurrent `soxr_create` calls could segfault the service when two calls start at once. |
| `643f3ee` | Room hub for the grid (a hidden LiveKit participant per room), the `video.layout` setting, and the `ENABLE_VIDEO_COMPOSITE` image build. |

How video flows:

```
SIP endpoint ──H.264 RTP──► LiveKit SIP ──► camera track in the room       (no transcoding)

Room ─► layout "speaker": active speaker's H.264 track ─► SIP endpoint      (no transcoding)
     └► layout "grid":    all cameras ─► one composer per room ─► one encoder per
                          endpoint group ─► SIP endpoints                    (GStreamer)
```

Standards and endpoint behaviour supported:

- **H.264:** packetization modes 1 and 0, Constrained Baseline, level and `max-fs` handling (RFC 6184).
- **RTCP:** on its own port (port + 1), which Cisco CE uses, or muxed with RTP (`rtcp-mux`, RFC 5761).
- **Keyframe requests:** PLI and FIR (RFC 4585, RFC 5104), plus SIP INFO fast update for legacy Polycom and Tandberg.
- **Bandwidth:** `b=AS` / `b=TIAS` are sent and honoured.
- **SRTP:** SDES keys per m-line.
- **Presentation:** slides (`a=content:slides`) and BFCP are **declined** (port 0), so calls continue with main video only.

---

## 2. Choosing a build

| | Default image | Image with `ENABLE_VIDEO_COMPOSITE=1` |
|---|---|---|
| Layout `speaker` (active speaker) | yes | yes |
| Layout `grid` (participants composed, named, up to `max_tiles`) | no, falls back to `speaker` | yes |
| Endpoints that only accept packetization mode 0 | get no room video | get the grid |
| Rooms whose browsers publish VP8 only | the endpoint gets no room video | the grid decodes VP8 |
| CPU per call | very low (packet forwarding) | see [Sizing](#10-sizing) |
| Image size | small (Debian slim + libopus/soxr) | ~1.2 GB (GStreamer plugin sets) |

**Recommendation:**
- Use the **composite image** if you have Cisco or Poly room systems, or browsers you can't switch to H.264.
- Otherwise use the **default image** with `layout: speaker`. It's the cheapest option and has the lowest latency.

---

## 3. Building the image

Run these from the repository root.

```bash
# Default image (no GStreamer)
docker build -f build/sip/Dockerfile -t <registry>/livekit-sip:video .
```

```bash
# With grid composition (GStreamer, x264, VA-API, libav)
docker build -f build/sip/Dockerfile --build-arg ENABLE_VIDEO_COMPOSITE=1 \
  -t <registry>/livekit-sip:video-composite .
```

```bash
# Multi-arch, pushed to your registry
docker buildx build --platform linux/amd64,linux/arm64 -f build/sip/Dockerfile \
  --build-arg ENABLE_VIDEO_COMPOSITE=1 -t <registry>/livekit-sip:video-composite --push .
```

The vendored media-sdk in `third_party/` is copied in by the Dockerfile; no extra steps are needed.

For development, `build/video-dev/Dockerfile` is the build image plus GStreamer development files. Use it to run
the composite tests:

```bash
docker build -t livekit-sip-video-dev build/video-dev
```

```bash
docker run --rm -v "$PWD":/src -v livekit-sip-gomod:/go/pkg/mod -w /src livekit-sip-video-dev \
  go test -tags gst ./pkg/videomix/...
```

---

## 4. Configuration

The service reads YAML from `SIP_CONFIG_FILE` (a path) or `SIP_CONFIG_BODY` (the YAML itself).
`api_key`, `api_secret` and `ws_url` can also come from the `LIVEKIT_API_KEY`, `LIVEKIT_API_SECRET` and
`LIVEKIT_WS_URL` environment variables.

### 4.1 Complete example

```yaml
# --- LiveKit connection (required) ---
api_key: APIxxxxxxxx              # or env LIVEKIT_API_KEY
api_secret: xxxxxxxxxxxxxxxx      # or env LIVEKIT_API_SECRET
ws_url: wss://livekit.example.com # or env LIVEKIT_WS_URL. The grid hub also joins rooms through this URL.
redis:
  address: redis.example.internal:6379   # the same Redis as your LiveKit server
  # username: ...
  # password: ...
  # db: 0

# --- SIP signaling ---
sip_port: 5060                    # UDP and TCP
# tls:                            # SIP over TLS (Cisco CUCM/Expressway trunks usually use it)
#   port: 5061
#   certs:
#     - cert_file: /sip/tls/tls.crt
#       key_file: /sip/tls/tls.key
#   min_version: tls1.2

# --- Media ---
rtp_port: 10000-20000             # UDP range for RTP/RTCP. Video calls use 3 ports each (see 5.2).
use_external_ip: true             # advertise the public IP in SDP (discovered with STUN)
# nat_1_to_1_ip: 203.0.113.10     # or set the public IP yourself (static NAT)
# media_nat_1_to_1_ip: 203.0.113.11  # if media leaves from a different public IP than signaling
# symmetric_rtp: true             # send media back to where it comes from (helps with NAT'd endpoints)

# --- Operations ---
health_port: 8080                 # GET / -> 200 OK, 429 under load, 503 otherwise
prometheus_port: 6789
max_cpu_utilization: 0.8          # above this the node reports "under load" (429) and takes fewer calls
logging:
  level: info

# --- Video (new) ---
video:
  enabled: true                   # off by default
  max_bitrate_kbps: 2048          # most video we ask SIP endpoints to send (b=AS / b=TIAS)
  layout: auto                    # "auto" (default), "speaker" or "grid" (auto and grid need the composite image)
  composite:                      # used by "grid", and for mode-0-only endpoints
    width: 1280                   # size of the composed picture (default 1280x720)
    height: 720
    fps: 15                       # default 15; 30 roughly doubles encoder CPU
    hw_accel: auto                # auto | vaapi | nvenc | none
    max_tiles: 9                  # most tiles in the grid (default 9); more people: "+N" tile
```

### 4.2 Video options

| Key | Default | Meaning |
|---|---|---|
| `video.enabled` | `false` | Offer and accept H.264 video on SIP calls. When `false`, nothing about calls changes. |
| `video.max_bitrate_kbps` | `2048` | The most video bitrate we ask the SIP endpoint to send us, advertised as `b=AS` and `b=TIAS`. Composed video sent to an endpoint is also capped by this value and by the endpoint's own `b=TIAS`. |
| `video.layout` | `auto` | `speaker`: the active speaker's camera, forwarded without transcoding. `grid`: all cameras composed into one picture; needs the composite image, and falls back to `speaker` otherwise. `auto`: `speaker` in a 1:1 call, meaning 2 people in the room in any mix: SIP↔SIP, SIP↔H.323, H.323↔H.323, or an endpoint with one WebRTC user. `grid` while 3 or more people are in the room. People are SIP/H.323 endpoints and regular WebRTC users (browser or app, camera on or off); agents, egress and ingress don't count. In a 1:1 with a WebRTC user whose camera is VP8/VP9, that one camera is still transcoded, because endpoints take only H.264. Switches happen at keyframes, and the grid stops 30 s after it was last shown. Needs the composite image (otherwise it is `speaker`). Unknown values mean `speaker`. |
| `video.composite.width` / `height` | `1280` / `720` | Size of the composed picture. Each endpoint gets it scaled to what it can receive: 1280×720, 768×432, 640×360 or 320×180, depending on its `max-fs` or level. |
| `video.composite.fps` | `15` | Frame rate of the grid. |
| `video.composite.max_tiles` | `9` | Most tiles in the grid (at least 2). Every SIP/H.323 endpoint and WebRTC user gets a tile, camera on or off; agents get one only with a camera on. Each tile shows the participant's name at the bottom left; a tile whose camera is off shows their initials in the centre. With more participants than tiles, the last tile shows "+N" and the others go to the most recent speakers: someone without a tile who speaks takes, in place, the tile of whoever spoke least recently (at most one swap every 2 s). Cameras of participants without a tile aren't decoded. |
| `video.composite.hw_accel` | `auto` | `auto` uses VA-API (if `/dev/dri/renderD128` exists) or NVENC (if the plugin loads), otherwise x264. `none` forces software. Mode-0 endpoints always use x264, since hardware encoders can't limit slice size. |

### 4.3 Per-call switch: the `sip.video` feature flag

A call's feature flag `sip.video` (`"true"` or `"false"`) overrides `video.enabled` for that call.
Feature flags come from LiveKit server's dispatch response. A self-hosted LiveKit server has no API for
setting them, so **in a self-hosted deployment `video.enabled` is the on/off switch.**

To serve audio-only and video trunks differently, run two SIP deployments with different configs, and point
each trunk's SIP traffic at the matching deployment.

---

## 5. Network and ports

### 5.1 Ports to open

| Port | Protocol | Purpose |
|---|---|---|
| 5060 | UDP + TCP | SIP signaling (`sip_port`) |
| 5061 | TCP | SIP over TLS (`tls.port`), if used |
| 10000–20000 | UDP | RTP and RTCP for audio and video (`rtp_port`) |
| 1719 | UDP | H.323 gatekeeper RAS (`registrar.h323.ras_port`), if enabled |
| 1720 | TCP | H.323 call signalling (`registrar.h323.call_port`), if enabled |
| 1718 | UDP (multicast 224.0.1.41) | H.323 gatekeeper discovery, if `multicast_discovery` |
| 8080 | TCP | health checks (`health_port`); internal only |
| 6789 | TCP | Prometheus metrics (`prometheus_port`); internal only |

Outbound, the service needs to reach `ws_url` (wss, normally 443), the LiveKit server's WebRTC media
(UDP 50000–60000 or TURN by default) and Redis. With `layout: grid`, the hub also connects to every room that
uses it, through the same `ws_url`.

### 5.2 Port budget

- **Audio-only calls** use 1 RTP port.
- **Video calls** use 3 ports: 1 for audio, plus an even/odd pair for video RTP and RTCP. Cisco CE sends RTCP on
  the next port when `rtcp-mux` isn't negotiated, so the pair is always reserved.
- **Closed calls** keep their port briefly while draining (`rtp_draining_*`).

A range of 10000–20000 (10,001 ports) therefore allows roughly 3,000 concurrent video calls per node.
Widen the range if you need more.

### 5.3 NAT and public IPs

SIP endpoints send media to the IP address in our SDP, so it must be the address they can reach:

- **Public cloud VM or node with a public IP:** `use_external_ip: true`.
- **Behind a static 1:1 NAT:** `nat_1_to_1_ip: <public IP>`, plus `media_nat_1_to_1_ip` if media leaves from a
  different IP.
- **Endpoints behind NAT:** `symmetric_rtp: true` sends media to wherever the endpoint's packets come from.
  That's usually right for remote video endpoints.

**Do not put RTP behind a load balancer or Kubernetes Service:** the IP in the SDP must be the node itself.
That's why the pod uses host networking (see section 8).

### 5.4 Firewall

Allow UDP 10000–20000 inbound from your SIP providers or endpoints (or from anywhere, for internet endpoints),
plus the SIP ports. Video needs no extra rules beyond the RTP range.

---

## 6. LiveKit side requirements

1. **Trunks and dispatch rules** work as before (`lk sip inbound create`, `lk sip dispatch create`, and so on). Video needs no new SIP resources.
2. **Browsers should publish H.264** for `layout: speaker`, because the active speaker is forwarded without transcoding. In the LiveKit JS SDK:
   ```js
   room.localParticipant.publishTrack(track, { videoCodec: 'h264' })
   // or keep VP8/VP9/AV1 and add an H.264 backup:
   // { videoCodec: 'vp9', backupCodec: { codec: 'h264' } }
   ```
   Tracks that aren't H.264 are skipped by `speaker`. The `grid` layout decodes both H.264 and VP8.
3. **Simulcast** should stay on (the default). The service picks the layer from the endpoint's capabilities,
   instead of always taking the lowest layer.
4. The SIP endpoint's camera appears in the room as a **camera track** named `<participant identity> video`.
5. The grid hub joins each room it serves as a **hidden** participant named `sip-video-<node id>`. It can only
   subscribe and is invisible to other participants. Its token is signed with this service's `api_key` and
   `api_secret`.

---

## 7. Running with Docker

The container needs **host networking**: Docker can't publish a 10,000-port UDP range efficiently, and the SDP
must carry the host's IP.

```bash
docker run -d --name livekit-sip --restart unless-stopped \
  --network host \
  -v /etc/livekit-sip/config.yaml:/sip/config.yaml:ro \
  <registry>/livekit-sip:video-composite
```

The image's entrypoint already reads `/sip/config.yaml`. With VA-API hardware encoding, also pass the GPU:

```bash
docker run -d --name livekit-sip --restart unless-stopped \
  --network host \
  --device /dev/dri:/dev/dri --group-add "$(stat -c %g /dev/dri/renderD128)" \
  -v /etc/livekit-sip/config.yaml:/sip/config.yaml:ro \
  <registry>/livekit-sip:video-composite
```

### docker-compose

```yaml
services:
  sip:
    image: <registry>/livekit-sip:video-composite
    network_mode: host
    restart: unless-stopped
    environment:
      LIVEKIT_API_KEY: ${LIVEKIT_API_KEY}
      LIVEKIT_API_SECRET: ${LIVEKIT_API_SECRET}
      SIP_CONFIG_BODY: |
        ws_url: wss://livekit.example.com
        redis:
          address: redis.example.internal:6379
        sip_port: 5060
        rtp_port: 10000-20000
        use_external_ip: true
        health_port: 8080
        prometheus_port: 6789
        logging:
          level: info
        video:
          enabled: true
          max_bitrate_kbps: 2048
          layout: grid
          composite:
            width: 1280
            height: 720
            fps: 15
            hw_accel: auto
    # devices: ["/dev/dri:/dev/dri"]   # VA-API
```

---

## 8. Running on Kubernetes

Notes on this design:
- **`hostNetwork: true`** is required, for the same reasons as Docker: the RTP range, and SDP carrying the node's IP.
- Run **one pod per node**, because two pods on one node would fight over port 5060 and the RTP range. A
  `DaemonSet` on dedicated nodes does that naturally. A `Deployment` with pod anti-affinity works too.
- **SIP providers and endpoints address the nodes directly** (DNS A/SRV records listing the node IPs, or
  `externalIPs`). A Kubernetes `Service` is not used for SIP or RTP.

### 8.1 Namespace, Secret and ConfigMap

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: livekit-sip
---
apiVersion: v1
kind: Secret
metadata:
  name: livekit-sip-keys
  namespace: livekit-sip
type: Opaque
stringData:
  LIVEKIT_API_KEY: APIxxxxxxxx
  LIVEKIT_API_SECRET: xxxxxxxxxxxxxxxx
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: livekit-sip-config
  namespace: livekit-sip
data:
  config.yaml: |
    ws_url: wss://livekit.example.com
    redis:
      address: redis.livekit.svc.cluster.local:6379
    sip_port: 5060
    rtp_port: 10000-20000
    use_external_ip: true          # or nat_1_to_1_ip per node, see 8.4
    health_port: 8080
    prometheus_port: 6789
    max_cpu_utilization: 0.8
    logging:
      level: info
    video:
      enabled: true
      max_bitrate_kbps: 2048
      layout: grid                 # "speaker" with the default image
      composite:
        width: 1280
        height: 720
        fps: 15
        hw_accel: auto
```

### 8.2 DaemonSet (one pod per SIP node)

Label the nodes that should run SIP: `kubectl label node <node> livekit-sip=true`.

```yaml
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: livekit-sip
  namespace: livekit-sip
spec:
  selector:
    matchLabels: {app: livekit-sip}
  updateStrategy:
    type: RollingUpdate
    rollingUpdate: {maxUnavailable: 1}
  template:
    metadata:
      labels: {app: livekit-sip}
      annotations:
        prometheus.io/scrape: "true"
        prometheus.io/port: "6789"
    spec:
      hostNetwork: true
      dnsPolicy: ClusterFirstWithHostNet   # still resolve cluster DNS (Redis) with host networking
      nodeSelector:
        livekit-sip: "true"
      # Calls in progress are dropped on shutdown; give them time to end during rollouts.
      terminationGracePeriodSeconds: 3600
      containers:
        - name: sip
          image: <registry>/livekit-sip:video-composite   # entrypoint reads /sip/config.yaml
          envFrom:
            - secretRef: {name: livekit-sip-keys}
          ports:
            - {name: sip-udp, containerPort: 5060, protocol: UDP}
            - {name: sip-tcp, containerPort: 5060, protocol: TCP}
            - {name: health, containerPort: 8080, protocol: TCP}
            - {name: metrics, containerPort: 6789, protocol: TCP}
          volumeMounts:
            - {name: config, mountPath: /sip/config.yaml, subPath: config.yaml, readOnly: true}
          readinessProbe:       # 429 (under load) takes the pod out of rotation
            httpGet: {path: /, port: health}
            periodSeconds: 5
            failureThreshold: 2
          livenessProbe:
            httpGet: {path: /, port: health}
            initialDelaySeconds: 10
            periodSeconds: 20
            failureThreshold: 6  # tolerate short "under load" spells
          resources:
            requests: {cpu: "4", memory: 2Gi}
            limits: {memory: 4Gi}  # no CPU limit: throttling causes audio/video glitches
      volumes:
        - name: config
          configMap: {name: livekit-sip-config}
```

The liveness probe treats `429 Under load` as a failure. If your nodes run hot for long periods, increase
`failureThreshold`, or use a `tcpSocket` liveness probe on the health port instead.

### 8.3 Deployment alternative

If you prefer a `Deployment`, keep `hostNetwork: true` and make sure two pods never share a node:

```yaml
spec:
  replicas: 3
  strategy:
    type: RollingUpdate
    rollingUpdate: {maxSurge: 0, maxUnavailable: 1}   # a new pod needs the node's ports to be free
  template:
    spec:
      hostNetwork: true
      affinity:
        podAntiAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            - labelSelector:
                matchLabels: {app: livekit-sip}
              topologyKey: kubernetes.io/hostname
      # ...same container spec as the DaemonSet
```

### 8.4 Public IP per node

`use_external_ip: true` discovers each node's public IP with STUN, which works on most clouds.
If nodes sit behind static NAT and STUN isn't possible, give each node its IP through the environment and
build the config at start-up:

```yaml
          env:
            - name: NODE_PUBLIC_IP
              valueFrom: {fieldRef: {fieldPath: status.hostIP}}  # or an annotation or label holding the public IP
          command: ["sh", "-c"]
          args:
            - |
              sed "s/__PUBLIC_IP__/${NODE_PUBLIC_IP}/" /sip/config.tmpl > /tmp/config.yaml &&
              exec livekit-sip --config=/tmp/config.yaml
```

The ConfigMap key `config.tmpl` then contains `nat_1_to_1_ip: __PUBLIC_IP__` in place of `use_external_ip`.

### 8.5 Network policy and cloud firewall

`hostNetwork` pods bypass most `NetworkPolicy` implementations, so open the ports from
[section 5.1](#51-ports-to-open) in the **cloud security group or firewall** of the SIP nodes.

---

## 9. Hardware acceleration

Hardware acceleration applies to the composite image with `layout: grid` (and to mode-0 endpoints) only.
Speaker forwarding does no decoding or encoding.

### VA-API (Intel iGPU / Arc, AMD)

The image includes the VA-API GStreamer plugin (`gstreamer1.0-plugins-bad`). It needs:

- **Docker:** `--device /dev/dri`, and a group that can open `/dev/dri/renderD128`.
- **Kubernetes:** the Intel GPU device plugin, with `resources.limits: {gpu.intel.com/i915: 1}`. For AMD, use
  the AMD GPU device plugin, or mount `/dev/dri` with `hostPath` and add `securityContext.supplementalGroups`
  with the render group.
- **Driver in the image:** the image does not include the VA driver itself. Add `intel-media-va-driver`
  (newer Intel) or `mesa-va-drivers` (AMD) to the runtime stage of `build/sip/Dockerfile`.

With `hw_accel: auto`, VA-API is used when `/dev/dri/renderD128` exists. `hw_accel: vaapi` forces it.

### NVENC (NVIDIA)

- **Runtime:** NVIDIA container toolkit / GPU operator, with `resources.limits: {nvidia.com/gpu: 1}` and
  `NVIDIA_DRIVER_CAPABILITIES=video,compute,utility`.
- **Plugin:** `nvh264enc` and `nvh264dec` are in `gstreamer1.0-plugins-bad` (`nvcodec`). They load at runtime
  when the driver libraries are present.
- Set `hw_accel: nvenc`, or leave it on `auto`.

### Software only

`hw_accel: none` uses x264 (ultrafast, zerolatency) for encoding and libav for decoding. That's what the
measurements below use.

---

## 10. Sizing

**Layout `speaker`.** Per video call, the cost is RTP header rewriting and SRTP, a small fraction of a core:

| Item | Cost |
|---|---|
| Room subscriptions per call | 1 video track (2 during a speaker switch) |
| Bandwidth | about `max_bitrate_kbps` each way, per call |

**Layout `grid`.** The cost depends on the number of **rooms** and **encoder groups**, not the number of calls:

- **Per room:** decode each camera (at a simulcast layer sized to its tile) plus compose the picture.
- **Per room, per group:** one encode. A group is resolution × bitrate tier × packetization mode. Typical rooms
  have 1–3 groups.

Measured with software codecs (x264), 4 inputs composed at 640×360 and 15 fps, on 4 cores of an arm64 Docker VM.
Percentages are of one core:

| Calls in the room | Encoders | Mixer CPU (total) |
|---|---|---|
| 1 | 1 | 26% |
| 3 | 2 | 29% |
| 10 | 2 | 32% |

A 1280×720 composite has not been measured yet; it costs several times more than 640×360. Measure on your
own hardware before committing to capacity. Re-run the measurement in the dev image with:

```bash
docker run --rm --cpus=4 -e VIDEOMIX_CPU=1 -v "$PWD":/src -v livekit-sip-gomod:/go/pkg/mod -w /src \
  livekit-sip-video-dev go test -tags gst -run TestMixerCPU -v ./pkg/videomix/
```

`max_cpu_utilization` (default 0.9) makes a node report itself as under load before it saturates.
The readiness probe then takes it out of rotation.

---

## 11. Checking that it works

### Logs

Search the logs for these messages, in roughly this order for a working video call:

| Message | Meaning |
|---|---|
| `video started` | Video was negotiated. The log line includes the payload type, `profileLevelID`, `packetizationMode`, `rtcpMux`, `srtp`, `fir`/`pli`, `peerBitrate` and `peerDirection`. |
| `published SIP video track` | The endpoint's camera is in the room. |
| `forwarding room video to SIP` | Layout `speaker` is active (includes the chosen simulcast quality). |
| `switching SIP video` | Active speaker switch (track and participant). |
| `sending composed room video to SIP` | Layout `grid` is active for the call (includes the output spec). |
| `video composition joined room` / `video mixer encoder started` | The grid hub is running. |
| `rejecting video` | Video was declined; the log line says why: codec, crypto or transport. The call continues audio-only. |
| `cannot allocate video port, continuing without video` | The RTP range is exhausted. |
| `SIP endpoint only accepts H.264 packetization mode 0 and composed video is unavailable` | Deploy the composite image for this endpoint. |
| `composed video unavailable, forwarding the active speaker` | `layout: grid` on the default image. |

Set `logging.level: debug` to also see keyframe requests (`requested keyframe`), RTCP problems, and
`peer limits video bitrate` (TMMBR).

### Smoke tests

1. **Audio still works with video off.** Set `video.enabled: false` and place a call: the answer has the same m-lines, with video at port 0.
2. **Softphone.** Use Linphone or MicroSIP with H.264 enabled. Call into a room where a browser publishes H.264.
   Each side should see the other within about 1–2 seconds. If either side stays black, look for
   `requested keyframe` in debug logs and check that UDP reaches the RTP range.
3. **Cisco/Poly.** Call from the room system. Check `video started` for `fir=true` and `rtcpMux=false` (Cisco CE).
   The slides and BFCP lines should be answered with port 0.
4. **Grid.** With `layout: grid` and three browsers in a room, the endpoint should see a 2×2 grid. Calls from
   other endpoints in the same room share one `video mixer encoder started` line per group.

### Metrics

The existing Prometheus metrics (calls, packets, errors) cover video calls as well. There are no video-specific
metrics yet; see the limitations below.

---

## 12. SIP registrar and extension calls

The service can also be a SIP registrar. SIP endpoints (Poly, Cisco, softphones) register as extensions,
for example `1001@crc.daakia.ai`, and call each other like on a PBX. The call runs through a LiveKit room, so
WebRTC users can join it.

### 12.1 What happens on a call

- **Extension to extension:** when registered `1001` dials `1002`:
  1. The INVITE is challenged (407) and authenticated as `1001`. The authenticated user is the caller ID; the
     From header is not trusted.
  2. `1001` joins the room `ext-1001` (`room_prefix` + the caller's extension) and hears ringing.
  3. Every registered device of `1002` is dialed into the same room at once. The first to answer wins and the
     others are cancelled.
  4. `1001` gets 200 OK only when `1002` answers. If every device fails, `1001` gets 486 Busy Here (any device
     busy or declined) or 480 Temporarily Unavailable.
- **Hang-up:** like a phone call, when either side hangs up the other side is hung up too, unless someone
  other than a SIP endpoint (a WebRTC user, an agent) is still in the room. Then the remaining participants
  carry on.
- **WebRTC users** join the call by joining the room, for example
  `https://crc.daakia.ai:3443/rooms/ext-1001`. Video follows `video.layout` as for any call.
- **Anything else:** a registered endpoint dialing a name that is not a registered extension (a meeting ID such
  as `my-test-room`) takes the usual path: trunk match, then dispatch rules. An inbound trunk must match these
  calls, as for any SIP call.
- **Numbering:** extension numbers and meeting-room IDs are one number space, unique across SIP endpoints,
  H.323 endpoints and rooms. Every call from a registered endpoint (SIP or H.323) or a room is routed the same
  way: a number with registered devices rings them; anything else is a meeting, routed by the dispatch rules.
  An extension with no device registered is therefore treated as a meeting ID, which no rule matches.
- **Calls from elsewhere:** calls whose From host is not the registrar's domain or one of its aliases are not
  affected: they take the trunk and dispatch path as before.

### 12.2 Configuration

```yaml
registrar:
  enabled: true
  domain: crc.daakia.ai            # required: digest realm and AOR domain
  aliases: [148.113.58.122]        # other hosts endpoints may use for the domain
  default_expires: 3600            # seconds
  min_expires: 60                  # shorter requests get 423 Interval Too Brief
  max_expires: 3600
  nat_max_expires: 120             # cap when the source address differs from the Contact
  max_contacts: 5                  # devices per extension; the oldest is dropped
  room_prefix: "ext-"
  ringing_timeout: 45s             # how long the callee's devices ring
  auth:
    mode: accept_all               # see 12.3
  nonce_ttl: 5m
  failed_auth: {max: 10, window: 1m, ban: 10m}   # per source IP and per username
```

Endpoint settings: register to `crc.daakia.ai` (or the VM's IP) as user `1001`, with any password while
`auth.mode` is `accept_all`. TLS on 5061 is recommended where endpoints support it, since digest over UDP
shows usernames on the wire.

### 12.3 Authentication

- **`accept_all`** (default): every REGISTER is challenged (401) and every call from an endpoint (407), and
  any credentials are accepted. The username becomes the extension. **Anyone can register any extension**:
  use it only for testing, or behind a firewall.
- **`http`** (planned): the registrar will ask an account service. The interface and its JSON contract are in
  `pkg/registrar/auth.go`:
  - Request: `{"username", "realm", "device_id", "source_ip", "user_agent", "method"}`.
  - Response: `{"allowed", "extension", "display_name", "ha1_md5", "ha1_sha256"}`, or `"password"`.
  - HA1 values let the service keep passwords out of the SIP nodes.
- Digest offers MD5, then SHA-256 (RFC 8760), with `qop=auth`. Nonces are signed with a key derived from
  `api_secret`, so any node can check them. Expired nonces get `stale=true`, and replayed nonce counts are
  refused.
- Repeated failures ban the source IP and the username for `failed_auth.ban`; they then get 403.

### 12.4 Where registrations live

Registrations are kept in the same Redis as LiveKit, under `sipreg:aor:<extension>@<domain>`:
- each key is a hash of the extension's devices (bindings) as JSON;
- each binding records its Contact, the address the REGISTER came from, the transport, the SIP node, its
  expiry, the device's `+sip.instance`, and its User-Agent;
- the key expires with its longest binding, so nothing needs cleaning up.

To look at registrations:

```bash
docker exec -it livekit-redis-1 redis-cli --scan --pattern 'sipreg:aor:*'
```

```bash
docker exec -it livekit-redis-1 redis-cli HGETALL sipreg:aor:1001@crc.daakia.ai
```

Losing them is harmless: endpoints register again within one registration period.

### 12.5 NAT

- Calls to an endpoint go to the address its REGISTER came from, not its Contact, which is often a private
  address. Over TCP/TLS they reuse the endpoint's own connection.
- An endpoint whose Contact differs from its source address is held to `nat_max_expires` (default 120 s), so
  it re-registers often enough to keep its NAT binding open.
- Idle TCP/TLS connections are kept for `max_expires` + 1 minute, so endpoints that refresh by re-registering
  are not cut off.
- INVITEs offering video are larger than 1300 bytes. Over UDP they are sent anyway and rely on IP
  fragmentation, as endpoints do with their own offers.

### 12.6 Registrar limitations

- **One SIP node:** a device whose registration is held by another node is not rung. Bindings already record
  their node, so routing between nodes can be added.
- **RFC 5626 outbound is not offered:** we don't answer CRLF keepalives, so endpoints are not told to use
  outbound flows; they keep their NAT binding alive by re-registering.
- **Not included:** call waiting, voicemail, presence/BLF (SUBSCRIBE), transfers between extensions.
- **Offline extensions:** with `accept_all`, an extension nobody has registered cannot be told apart from a
  meeting ID, so calling it falls through to dispatch rules.

### 12.7 H.323 gatekeeper

The registrar can also be an H.323 gatekeeper (H.225.0 RAS). H.323 endpoints register extensions of the same
domain: an endpoint registering E.164 `1001` becomes extension `1001@crc.daakia.ai`, next to that extension's SIP
devices. Registered endpoints can also **call rooms with audio** (section 12.8), and **be called** from SIP
phones, other H.323 endpoints and rooms (section 12.9).

What it does:

- **Discovery (GRQ → GCF)** on UDP 1719, and on the multicast group 224.0.1.41:1718 with
  `multicast_discovery`. A unicast GRQ naming another gatekeeper ID is answered anyway (we are the gatekeeper at
  that address); a multicast one is ignored. H.323 version 1 endpoints are refused.
- **Registration (RRQ → RCF)**: the extension is the account's `extension` when the account service gives one,
  else the endpoint's first E.164 alias, else a name alias usable as an extension (no spaces), else the user
  part of an e-mail/URL alias. No usable alias gets RRJ `invalidAlias`. The gatekeeper assigns an endpoint
  identifier and a time to live.
- **Keepalives (lightweight RRQ)** refresh the registration. An unknown or expired identifier gets RRJ
  `fullRegistrationRequired`, and the endpoint registers again.
- **Unregistration (URQ → UCF)**: by endpoint identifier, or by alias from the registered address. Without a
  verified password token, only the address the endpoint registered from may unregister it.
- **The same device registering again** (a reboot, a retransmitted RRQ) keeps its identifier and one
  registration. A device moving to another extension frees the old one.
- **H.460.18:** an endpoint announcing H.460.18 in its RRQ (a Poly does: `supportedFeatures {9, 18}`) gets it
  enabled in the RCF. Behind NAT, its time to live is capped at `h46018_ttl` (default 20 s), so its keepalives
  hold open the NAT binding we announce calls through (12.9). The log line `H.323 endpoint registered` shows
  `h46018` and `behindNAT`.
- **Calls:** see 12.8 and 12.9. LRQ gets LRJ.

Configuration (inside `registrar`, which must be enabled):

```yaml
registrar:
  enabled: true
  domain: crc.daakia.ai
  h323:
    enabled: true
    gatekeeper_id: ""             # default: the domain
    ras_port: 1719
    multicast_discovery: false    # 224.0.1.41:1718
    default_ttl: 300              # seconds, when the endpoint asks none
    min_ttl: 30
    max_ttl: 3600
    nat_max_ttl: 120              # cap when the RRQ comes from another address than the RAS address declared
    h46018_ttl: 20                # cap for H.460.18 endpoints behind NAT (5 to 30)
    timestamp_window: 5m          # how far an H.235 timestamp may be from our clock
    call_port: 1720               # H.225.0 call signalling (TCP), see 12.8
    disable_calls: false          # true: registration only
```

The gatekeeper listens on `listen_ip` (all addresses when unset) and gives endpoints the SIP signaling IP as its
RAS address (`use_external_ip` / `nat_1_to_1_ip` apply).

**Authentication** uses `registrar.auth` and `registrar.failed_auth`, like SIP:

- **`accept_all`**: every endpoint is accepted, password tokens or not. Anyone can register any extension.
- **With an account service**, every RRQ (and keepalive) must carry an H.235 password token:
  - **MD5** (`cryptoEPPwdHash`, often just "H.235 password"): the username is the token's alias.
  - **H.235.1 / Annex D** (HMAC-SHA1-96 over the message): the username is the token's sender ID. Our RCF and
    UCF are signed back with the same password.

  The account service must return the plain `password` for H.323 accounts (method `RRQ`): H.235 tokens cannot be
  checked against HA1 values. Tokens older or newer than `timestamp_window` are refused (keep endpoint clocks on
  NTP), and a token seen from another address than the one that first sent it is refused as a replay. Failures
  count toward the same bans as SIP.
  In GCF the gatekeeper names the mechanism to use: H.235.1 when the endpoint offers it, else MD5.

**Endpoint settings (Poly):** H.323 enabled, gatekeeper "specify" with the server's address (port 1719), H.323
extension (E.164) `1001`, H.323 name as you like. Leave the H.235 password empty while `auth.mode` is
`accept_all`: there is no password to sign our answers with, and some endpoints refuse unsigned answers once they
use a password.

**Where registrations live:** H.323 devices are bindings of their extension under `sipreg:aor:<extension>@<domain>`,
with `"protocol": "h323"`, the endpoint identifier as `device_id`, `h323:<ext>@<call signalling address>` as
contact, and the RRQ's source as `received`. Each endpoint identifier also has a record, so keepalives work on
any node:

```bash
docker exec -it livekit-redis-1 redis-cli --scan --pattern 'h323gk:ep:*'
```

**Testing without an endpoint:** `test/h323client` registers like an endpoint, sends keepalives and unregisters:

```bash
go run ./test/h323client -gk 127.0.0.1:1719 -e164 1001 -h323id "Room A"
```

```bash
go run ./test/h323client -gk 127.0.0.1:1719 -e164 1001 -h323id roomA -password secret -auth md5
```

`-auth h235.1` uses Annex D, `-stay` keeps the registration up until interrupted, `-v` prints the messages in hex.

**Metrics:** `livekit_sip_h323_ras_total{message,result}` counts requests by message and answer.

**Limits:** the gatekeeper never sends IRQs (endpoints stay registered through keepalives); it does not tell an
endpoint replaced by another one (the replaced endpoint learns it at its next keepalive).

### 12.8 H.323 calls into rooms

A registered H.323 endpoint dials a room the way a SIP phone does, and is in the room with audio both ways.

1. The endpoint asks its gatekeeper (us) for admission (ARQ). A registered endpoint gets ACF, pointing it at
   our call signalling port (TCP `call_port`, default 1720, on the signaling IP). Others get ARJ
   `callerNotRegistered`.
2. Its Setup arrives on TCP 1720. It is accepted only from a registered endpoint: the admitted call from the same
   address, or the endpoint identifier in the Setup from its registered address. Anything else gets
   ReleaseComplete (cause 21).
3. The call goes through **LiveKit's trunk authentication and dispatch rules, as a SIP call does**:
   - from: the caller's extension;
   - to: the dialed alias (the H.323 name or number, e.g. `my-test-room`);
   - source: the endpoint's public address.

   An inbound trunk must accept it, and a dispatch rule picks the room; PIN-protected rules prompt for the PIN.
   A trunk that asks for a password accepts the call: the endpoint is authenticated by its registration instead.
   No matching rule gets ReleaseComplete (cause 1).
4. **Media:**
   - **Codecs:** G.722, G.711 µ-law or A-law, preferred in that order, within the dispatch rule's codec
     settings.
   - **Negotiation:** Fast Start when the endpoint proposes it. Otherwise H.245 (capabilities, master/slave,
     logical channels), tunnelled in the call signalling, or on a separate TCP connection when the endpoint does
     not tunnel (Poly). For a separate connection we listen on an ephemeral TCP port, give it in the Connect,
     and accept the connection only from the caller's address. The endpoint connects to us, so this works
     from behind NAT, but the firewall must allow inbound TCP to ephemeral ports from H.323 endpoints.
   - **NAT:** media is sent where the endpoint's RTP comes from (symmetric RTP), so endpoints behind NAT work
     without H.460.18/19.
   - **Ports:** the same RTP range and media IP as SIP.
5. DTMF (H.245 user input and RFC 2833 events, payload type 101) goes to the room, and is used for PINs.
6. **Ending the call:**
   - The endpoint hanging up, the room closing, the participant being removed, the media timing out or the
     maximum call duration all end the call.
   - The endpoint gets ReleaseComplete (cause 16).
   - Its DRQ gets DCF.

Open TCP 1720 inbound, in addition to UDP 1719 and the RTP range. On a Poly, dial the room by its name or number
with the H.323 call type. Dial the plain number (`1001`): a Poly dialing an address (`1001@crc.daakia.ai`) places
an audio-only call (it asks the gatekeeper for 128 kbit/s and offers no video), though we accept both forms and
route them alike. To try it without an endpoint:

```bash
go run ./test/h323client -gk <server>:1719 -e164 1001 -h323id roomA -call my-test-room -duration 20s
```

It registers, calls, sends a 1 kHz tone as G.711 µ-law, prints the RTP it receives, hangs up, disengages and
unregisters.

Video works as for SIP calls (section 12.10). Not supported yet: content (H.239), H.460.19 (media traversal;
symmetric RTP is used instead), H.235 media encryption, and Q.931 overlap dialling.

### 12.9 Calls to H.323 endpoints

A registered H.323 endpoint rings like a SIP phone. An extension's SIP and H.323 devices ring together, the first
to answer wins, and the call runs through the room `ext-<caller>` as in 12.1.

**Who can call:**

- **A SIP phone** registered here, dialing the extension (`55555` dials `52798953`).
- **An H.323 endpoint** registered here, dialing the extension's number. A dialed alias that is not a registered
  extension (a meeting) goes to the dispatch rules as in 12.8.
- **A room**, with `CreateSIPParticipant` to the extension through an outbound trunk whose address is our domain
  (or the VM's IP, an alias):

  ```json
  {
    "sip_trunk_id": "<outbound trunk addressed to crc.daakia.ai>",
    "sip_call_to": "52798953",
    "room_name": "my-test-room",
    "participant_identity": "poly",
    "wait_until_answered": true
  }
  ```

  ```bash
  lk sip participant create participant.json
  ```

  The SIP service sees that the request URI is one of its own extensions and rings that extension's devices into
  the requested room itself, instead of sending the INVITE back to itself. With one device, its participant
  takes the requested identity; with several, each ringing device has its own. With `wait_until_answered`
  the request returns the device that answered, or the SIP status of the failure: 486
  (busy or declined), 480 (no answer, unreachable, or extension not registered). Extensions with only SIP
  devices are called this way too.

**How an endpoint is reached:**

1. **Behind NAT, with H.460.18** (Poly): we send a ServiceControlIndication from UDP 1719 to the address its RAS
   messages come from, through its NAT binding, retransmitted every 3 s up to three times. The endpoint answers
   (SCR) and opens a TCP connection to our port 1720, naming the call in a Facility. Our Setup goes on that
   connection.
2. **Without H.460.18**: we connect to the call signalling address it registered. An endpoint behind NAT without
   H.460.18 cannot be reached: its call fails as unavailable (480).

Then:

- **Setup:** to the endpoint's number, from the caller's extension, with the caller's name as display. No Fast
  Start and no tunnelling; it carries the address of an H.245 listener of ours, which the endpoint connects to
  (so it works from behind NAT). An endpoint giving its own H.245 address is connected to when that address is
  reachable; otherwise a Facility `startH245` gives it ours again.
- **Admission:** the endpoint's ARQ to answer (`answerCall`) gets ACF for calls we placed to it, ARJ otherwise.
- **Ringing:** Alerting sets the leg's `sip.callStatus` to `ringing`; the caller hears ringing (SIP: 180; H.323:
  Alerting).
- **Media:** we open our audio channel once its capabilities are known (G.722, then G.711 µ-law, then A-law,
  among those it receives) and accept its own; if it opens another codec than ours, ours is reopened with it.
  Symmetric RTP, as for calls from endpoints.
- **Keepalive:** an empty TPKT every 19 s on our signalling and H.245 connections.
- **Failures:** ReleaseComplete causes map to the caller's outcome: 17 (busy) → 486, 18/19 (no answer) → 480,
  21 (rejected) → 603, 1/3 → 404, anything else → 480. Ringing stops after `ringing_timeout`.
- **Hang-up** works from either side as in 12.1. We send ReleaseComplete (cause 16) and EndSession; the
  endpoint's DRQ gets DCF.

The firewall needs nothing new: UDP 1719, TCP 1720, inbound TCP to ephemeral ports (H.245) from endpoints, and
the RTP range.

**Trying it without endpoints:** `-answer` keeps the test client registered (offering H.460.18) and answers calls
with a tone; a second client calls it:

```bash
go run ./test/h323client -gk <server>:1719 -e164 2002 -h323id answerer -answer -duration 30s
```

```bash
go run ./test/h323client -gk <server>:1719 -e164 1001 -h323id caller -call 2002 -duration 20s
```

`-no-h46018` makes the answering client be called directly on the call signalling port it listens on.

**Limits:**

- **One node:** the node that places the call sends the SCI from its own RAS socket. With several SIP nodes, an
  endpoint behind NAT registered with another node is not reached.
- **Video** as in 12.10.
- **Call forwarding** (Facility `callForwarded` / `routeCallToGatekeeper`) from the endpoint is not followed.

### 12.10 H.323 video

H.323 calls get the same video as SIP calls, with the same settings (`video.enabled`, `video.layout`,
`video.max_bitrate_kbps`, `video.composite.*`, and the `sip.video` feature flag for calls dispatched into rooms):

- **The endpoint's camera** is published into the room as an H.264 track, without transcoding.
- **Room video to the endpoint** follows `video.layout`: `speaker` forwards the active speaker's H.264 camera
  without transcoding; `grid` sends the room's composed picture, sized for the endpoint; `auto` (the default)
  forwards in a 1:1 call (an extension call between a SIP phone and an H.323 endpoint transcodes no video,
  and neither does an endpoint alone with one WebRTC user on H.264) and sends the grid while 3 or more people
  are in the room.

Both call directions are covered: an endpoint calling a room, and calls to an endpoint (SIP phone, H.323
endpoint or room calling its extension).

How it is negotiated (H.245, next to audio, never delaying or failing it):

- **Codec:** H.264 only (H.241). Our capability set says we receive H.264 Baseline or High up to level 4.0, at
  most `video.max_bitrate_kbps`. Endpoints without H.264 (H.261/H.263 only) stay audio-only.
- **Our channel** opens once the endpoint's capabilities are known: Constrained Baseline, level 3.1 at most (720p),
  capped by its level, frame size and bit rate; packetization mode 1, or mode 0 when that is all it receives
  or it refuses mode 1. Mode-0 endpoints get the composed picture, as for SIP.
- **Its channel** is accepted when it is H.264. A second video channel (content, H.239) is refused; the call
  continues with main video.
- **Keyframes:** a keyframe needed from the endpoint (a new subscriber, packet loss) is asked with an H.245
  `videoFastUpdatePicture` command (and RTCP PLI). Its fast update commands reach the room's publishers or the
  grid encoder as keyframe requests.
- **Bit rate:** a `flowControlCommand` from the endpoint lowers the bit rate the composed picture is encoded at,
  when it comes before video starts.
- **Ports:** each call uses two more ports from the RTP range (RTP, and RTCP on the next port), with symmetric
  RTP for endpoints behind NAT. Nothing else to open.

Log lines to look for: `H.323 video` (what was agreed), `opening our video channel`, `remote video channel
accepted` or `refused`, then the SIP video lines (`video started`, `forwarding room video to SIP` or `sending
composed room video to SIP`). `H.323 call without video` means the endpoint offered no H.264, or video is off.

Limits: video agreed more than 10 s after the audio is ignored; content (H.239) is declined; a codec or
resolution change in the middle of the call (closing and reopening the channel) is not followed.

---

## 13. Known limitations

These are not done yet, so plan around them:

- **Tested with a Poly Studio X30** and browsers in LiveKit Meet. Cisco endpoints have not been tested yet.
- **Presentation (BFCP, slides)** is declined. A screen share in the room replaces the main video sent to SIP
  endpoints; endpoints' own content shares don't reach the room.
- **Session timers (RFC 4028)** are not implemented. We never advertise them, which the RFC allows, and CUCM then
  doesn't require refreshes. `UPDATE` requests are not handled.
- **Mid-call codec, crypto or rtcp-mux changes** in a re-INVITE are ignored; the original video stream continues.
  Direction (hold), destination and bandwidth changes are applied.
- **Grid layout:** it is a plain grid, with no active-speaker emphasis and no name labels.
- **Codecs:** SIP endpoints get H.264 only. Room cameras in VP8 or VP9 are transcoded; AV1 is not supported
  (there is no AV1 RTP depayloader in the image).
- **No video-specific Prometheus metrics yet**, for example forwarded packets, encoder groups or keyframe requests.
- **Composite image size** is about 1.2 GB, mostly from the GStreamer plugin sets. It can be trimmed to the
  plugins actually used.
- **Flaky test under load:** `TestTransfer` (`bye_after_success`) fails intermittently when the machine is busy.
  It does so at the same rate on `main` and on this branch.
