// Copyright 2023 LiveKit, Inc.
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

package config

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"time"

	"github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"

	"github.com/livekit/mediatransportutil/pkg/rtcconfig"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/logger/medialogutils"
	"github.com/livekit/protocol/logger/zaputil"
	"github.com/livekit/protocol/redis"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/psrpc"
	lksdk "github.com/livekit/server-sdk-go/v2"

	"github.com/livekit/sip/pkg/errors"
)

const (
	DefaultSIPPort    int = 5060
	DefaultSIPPortTLS int = 5061
)

var (
	DefaultRTPPortRange = rtcconfig.PortRange{Start: 10000, End: 20000}
)

const (
	// After a call closes we keep its RTP port bound and draining so a freshly
	// allocated call can't inherit a port a peer is still sending stale media to.
	DefaultRTPDrainingIdleTimeout = 30 * time.Second // release once no packets arrive for this long
	DefaultRTPDrainingDuration    = 10 * time.Minute // hard cap on how long a port stays draining
)

const (
	// DefaultSIPRegistrationExpiry is the registration lifetime requested from the registrar.
	// The registrar may grant less, or demand more with 423 Interval Too Brief.
	DefaultSIPRegistrationExpiry = 10 * time.Minute
	// DefaultSIPRegistrationKeepalive is how often an OPTIONS request is sent to the registrar
	// to keep the NAT binding open. NAT UDP mappings commonly expire after 30s, and providers
	// often refuse a registration interval short enough to refresh the mapping on its own.
	DefaultSIPRegistrationKeepalive = 25 * time.Second
	// MinSIPRegistrationExpiry is the shortest registration lifetime we allow to be configured.
	MinSIPRegistrationExpiry = 30 * time.Second
	// MaxSIPRegistrationExpiry is the longest registration lifetime, both as configured and as
	// a registrar can push us to with 423 Interval Too Brief.
	MaxSIPRegistrationExpiry = 24 * time.Hour
	// MinSIPRegistrationKeepalive is the shortest keepalive interval we allow to be configured.
	MinSIPRegistrationKeepalive = 5 * time.Second
)

// SIPRegistrationConfig makes this node register with a SIP registrar (RFC 3261, section 10),
// so that a provider can deliver inbound calls to a node it cannot address by a static IP.
//
// Registrations are per-node: each node that has them configured registers its own Contact.
// Point exactly one node at a given registrar account unless the provider supports (and you
// want) parallel forking to several contacts.
type SIPRegistrationConfig struct {
	// Registrar is the address of the registrar: "sip:host[:port][;transport=tcp]", or just
	// "host[:port]". It becomes the Request-URI of the REGISTER, and the destination it is
	// sent to.
	Registrar string `yaml:"registrar"`
	// Username is the user part of the address-of-record to register, and the digest username
	// unless AuthUsername is set.
	Username string `yaml:"username"`
	// Password is the digest password. May be empty if the registrar does not challenge.
	Password string `yaml:"password"`
	// AuthUsername overrides the digest username, for providers that issue one separately
	// from the address-of-record.
	AuthUsername string `yaml:"auth_username"`
	// Domain is the host part of the address-of-record. Defaults to the registrar host, which
	// is what most providers expect.
	Domain string `yaml:"domain"`
	// Expiry is the registration lifetime to request. Defaults to DefaultSIPRegistrationExpiry.
	Expiry time.Duration `yaml:"expiry"`
	// Keepalive is how often to send OPTIONS to the registrar to keep a NAT binding open.
	// Defaults to DefaultSIPRegistrationKeepalive. Set to a negative value to disable.
	Keepalive time.Duration `yaml:"keepalive"`
}

type TLSCert struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

type TLSConfig struct {
	Port       int       `yaml:"port"`        // announced SIP signaling port
	ListenPort int       `yaml:"port_listen"` // SIP signaling port to listen on
	Certs      []TLSCert `yaml:"certs"`
	KeyLog     string    `yaml:"key_log"`

	MinVersion string `yaml:"min_version"` // min TLS version, accepts: "tls1.0", "tls1.1", "tls1.2", "tls1.3"
	MaxVersion string `yaml:"max_version"` // max TLS version, accepts: "tls1.0", "tls1.1", "tls1.2", "tls1.3"

	// CipherSuites is an optional list of cipher suite names.
	// If not provided, Go's secure defaults are used.
	// Note: Only applies to TLS 1.0-1.2; TLS 1.3 cipher suites are not configurable.
	CipherSuites []string `yaml:"cipher_suites"`

	// WarnOnly disables enforcement of MinVersion, MaxVersion and CipherSuites.
	// Instead, a warning is logged for each handshake that negotiates a version or cipher suite outside of them.
	// Useful to check which connections would be affected before enforcing a stricter policy.
	WarnOnly bool `yaml:"warn_only"`

	// ALPNProtocols is an optional list of ALPN protocol names for TLS negotiation.
	// If not provided, defaults to ["sip"]. Set to an empty list to disable ALPN.
	// Some providers (e.g. Meta) reject the "sip" ALPN and require it to be disabled.
	ALPNProtocols []string `yaml:"alpn"`
}

type TCPConfig struct {
	DialPort rtcconfig.PortRange `yaml:"dial_port"`
}

type Config struct {
	Redis     *redis.RedisConfig `yaml:"redis"`      // required
	ApiKey    string             `yaml:"api_key"`    // required (env LIVEKIT_API_KEY)
	ApiSecret string             `yaml:"api_secret"` // required (env LIVEKIT_API_SECRET)
	WsUrl     string             `yaml:"ws_url"`     // required (env LIVEKIT_WS_URL)

	PSRPC rpc.PSRPCConfig `yaml:"psrpc,omitempty"`

	HealthPort           int                 `yaml:"health_port"`
	PrometheusPort       int                 `yaml:"prometheus_port"`
	PProfPort            int                 `yaml:"pprof_port"`
	SIPPort              int                 `yaml:"sip_port"`        // announced SIP signaling port
	SIPPortListen        int                 `yaml:"sip_port_listen"` // SIP signaling port to listen on
	SIPHostname          string              `yaml:"sip_hostname"`
	OutboundRouteHeaders []string            `yaml:"outbound_route_headers"` // Route headers prepended to outbound requests, e.g. "<sip:proxy:5060;transport=tcp;lr>"
	SIPRingingInterval   time.Duration       `yaml:"sip_ringing_interval"`   // from 1 sec up to 60 (default '1s')
	TCP                  *TCPConfig          `yaml:"tcp"`
	TLS                  *TLSConfig          `yaml:"tls"`
	RTPPort              rtcconfig.PortRange `yaml:"rtp_port"`
	Logging              logger.Config       `yaml:"logging"`
	ClusterID            string              `yaml:"cluster_id"` // cluster this instance belongs to
	MaxCpuUtilization    float64             `yaml:"max_cpu_utilization"`
	MaxActiveCalls       int                 `yaml:"max_active_calls"` // if set, used for affinity-based routing
	SIPTrunkIds          []string            `yaml:"sip_trunk_ids"`    // if set, only accept calls for these trunk IDs

	// SIPRegistrations makes this node register with the listed SIP registrars on startup.
	SIPRegistrations []SIPRegistrationConfig `yaml:"sip_registrations"`

	UseExternalIP bool   `yaml:"use_external_ip"`
	LocalNet      string `yaml:"local_net"` // local IP net to use, e.g. 192.168.0.0/24
	NAT1To1IP     string `yaml:"nat_1_to_1_ip"`
	ListenIP      string `yaml:"listen_ip"`

	UDPMaxPayload int `yaml:"udp_max_payload"`
	// if different from signaling IP
	MediaUseExternalIP bool   `yaml:"media_use_external_ip"`
	MediaNAT1To1IP     string `yaml:"media_nat_1_to_1_ip"`

	MediaTimeout        time.Duration `yaml:"media_timeout"`
	MediaTimeoutInitial time.Duration `yaml:"media_timeout_initial"`
	SymmetricRTP        bool          `yaml:"symmetric_rtp"`
	// RTPDrainingIdleTimeout / RTPDrainingDuration control how long a closed call's RTP
	// port is kept bound and draining before it can be reallocated. Set to a negative
	// value to disable. Zero uses the defaults.
	RTPDrainingIdleTimeout time.Duration   `yaml:"rtp_draining_idle_timeout"`
	RTPDrainingDuration    time.Duration   `yaml:"rtp_draining_duration"`
	IgnoreLocalAddrInSDP   bool            `yaml:"ignore_local_addr_in_sdp"` // enable symmetric RTP if local IP is specified in SDP
	Codecs                 map[string]bool `yaml:"codecs"`

	// HideInboundPort controls how SIP endpoint responds to unverified inbound requests.
	// Setting it to true makes SIP server silently drop INVITE requests if it gets a negative Auth or Dispatch response.
	// Doing so hides our SIP endpoint from (a low effort) port scanners.
	HideInboundPort bool `yaml:"hide_inbound_port"`
	// DisableRejectedInviteCache turns off the per-server cache that replays
	// a final INVITE rejection (keyed by Call-ID + From-tag) for retries
	// reusing the same identifiers.
	DisableRejectedInviteCache bool `yaml:"disable_rejected_invite_cache"`
	// AddRecordRoute forces SIP to add Record-Route headers to the responses.
	AddRecordRoute bool `yaml:"add_record_route"`

	// AllowPrivateDestinations permits SIP requests to be made to private,
	// loopback and other non-public addresses.
	//
	// Defaults to false.
	AllowPrivateDestinations bool `yaml:"allow_private_destinations"`

	// AudioDTMF forces SIP to generate audio DTMF tones in addition to digital.
	AudioDTMF              bool    `yaml:"audio_dtmf"`
	EnableJitterBuffer     bool    `yaml:"enable_jitter_buffer"`
	EnableJitterBufferProb float64 `yaml:"enable_jitter_buffer_prob"`

	// internal
	ServiceName string `yaml:"-"`
	NodeID      string // Do not provide, will be overwritten
	JaegerURL   string `yaml:"jaeger_url"` // for tracing
	// LoggerTee duplicates the log stream InitLogger builds. Set it before
	// Init; the zero value is a no-op.
	LoggerTee zaputil.Tee `yaml:"-"`

	// Experimental, these option might go away without notice.
	Experimental struct {
		// InboundWaitACK forces SIP to wait for an ACK to 200 OK before proceeding with the call.
		InboundWaitACK bool `yaml:"inbound_wait_ack"`
	} `yaml:"experimental"`
}

func NewConfig(confString string) (*Config, error) {
	conf := &Config{
		ApiKey:      os.Getenv("LIVEKIT_API_KEY"),
		ApiSecret:   os.Getenv("LIVEKIT_API_SECRET"),
		WsUrl:       os.Getenv("LIVEKIT_WS_URL"),
		ServiceName: "sip",
		PSRPC:       rpc.DefaultPSRPCConfig,
	}
	if confString != "" {
		if err := yaml.Unmarshal([]byte(confString), conf); err != nil {
			return nil, errors.ErrCouldNotParseConfig(err)
		}
	}

	if conf.Redis == nil {
		return nil, psrpc.NewErrorf(psrpc.InvalidArgument, "redis configuration is required")
	}

	return conf, nil
}

func (c *Config) Init() error {
	c.NodeID = guid.New("NE_")

	if c.SIPPort == 0 {
		c.SIPPort = DefaultSIPPort
	}
	if c.SIPPortListen == 0 {
		c.SIPPortListen = c.SIPPort
	}
	if tc := c.TLS; tc != nil {
		if tc.Port == 0 {
			tc.Port = DefaultSIPPortTLS
		}
		if tc.ListenPort == 0 {
			tc.ListenPort = tc.Port
		}
	}
	if c.RTPPort.Start == 0 {
		c.RTPPort.Start = DefaultRTPPortRange.Start
	}
	if c.RTPPort.End == 0 {
		c.RTPPort.End = DefaultRTPPortRange.End
	}
	if c.RTPDrainingIdleTimeout == 0 {
		c.RTPDrainingIdleTimeout = DefaultRTPDrainingIdleTimeout
	} else if c.RTPDrainingIdleTimeout < 0 {
		c.RTPDrainingIdleTimeout = 0 // disabled
	}
	if c.RTPDrainingDuration == 0 {
		c.RTPDrainingDuration = DefaultRTPDrainingDuration
	} else if c.RTPDrainingDuration < 0 {
		c.RTPDrainingDuration = 0 // disabled
	}
	if c.MaxCpuUtilization <= 0 || c.MaxCpuUtilization > 1 {
		c.MaxCpuUtilization = 0.9
	}
	if err := c.initRegistrations(); err != nil {
		return err
	}

	if err := c.InitLogger(); err != nil {
		return err
	}

	if c.UseExternalIP && c.NAT1To1IP != "" {
		return fmt.Errorf("use_external_ip and nat_1_to_1_ip can not both be set")
	}

	if c.MediaUseExternalIP && c.MediaNAT1To1IP != "" {
		return fmt.Errorf("media_use_external_ip and media_nat_1_to_1_ip can not both be set")
	}

	return nil
}

func (c *Config) initRegistrations() error {
	for i := range c.SIPRegistrations {
		r := &c.SIPRegistrations[i]
		if r.Registrar == "" {
			return fmt.Errorf("sip_registrations[%d]: registrar must be set", i)
		}
		if r.Username == "" {
			return fmt.Errorf("sip_registrations[%d]: username must be set", i)
		}
		switch {
		case r.Expiry == 0:
			r.Expiry = DefaultSIPRegistrationExpiry
		case r.Expiry < MinSIPRegistrationExpiry:
			return fmt.Errorf("sip_registrations[%d]: expiry must be at least %s", i, MinSIPRegistrationExpiry)
		case r.Expiry > MaxSIPRegistrationExpiry:
			return fmt.Errorf("sip_registrations[%d]: expiry must be at most %s", i, MaxSIPRegistrationExpiry)
		}
		switch {
		case r.Keepalive == 0:
			r.Keepalive = DefaultSIPRegistrationKeepalive
		case r.Keepalive < 0:
			r.Keepalive = 0 // disabled
		case r.Keepalive < MinSIPRegistrationKeepalive:
			return fmt.Errorf("sip_registrations[%d]: keepalive must be at least %s, or negative to disable", i, MinSIPRegistrationKeepalive)
		}
	}
	return nil
}

func (c *Config) InitLogger(values ...interface{}) error {
	zl, err := logger.NewZapLogger(&c.Logging, logger.WithTee(c.LoggerTee))
	if err != nil {
		return err
	}

	values = append(c.GetLoggerValues(), values...)
	l := zl.WithValues(values...)
	logger.SetLogger(l, c.ServiceName)
	lksdk.SetLogger(medialogutils.NewOverrideLogger(nil))

	return nil
}

// GetLoggerValues is used with zap logger
func (c *Config) GetLoggerValues() []interface{} {
	if c.NodeID == "" {
		return nil
	}
	return []interface{}{"nodeID", c.NodeID}
}

// GetLoggerFields is used with logrus
func (c *Config) GetLoggerFields() logrus.Fields {
	fields := logrus.Fields{
		"logger": c.ServiceName,
	}
	v := c.GetLoggerValues()
	for i := 0; i < len(v); i += 2 {
		fields[v[i].(string)] = v[i+1]
	}

	return fields
}

func GetLocalIP() (netip.Addr, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return netip.Addr{}, nil
	}
	type Iface struct {
		Name string
		Addr netip.Addr
	}
	var candidates []Iface
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagRunning == 0 {
			continue
		}
		if ifc.Flags&(net.FlagPointToPoint|net.FlagLoopback) != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			if ip4 := ipnet.IP.To4(); ip4 != nil {
				ip, _ := netip.AddrFromSlice(ip4)
				candidates = append(candidates, Iface{
					Name: ifc.Name, Addr: ip,
				})
				logger.Debugw("considering interface", "iface", ifc.Name, "ip", ip)
			}
		}
	}
	if len(candidates) == 0 {
		return netip.Addr{}, fmt.Errorf("no local IP found")
	}
	return candidates[0].Addr, nil
}
