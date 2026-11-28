// Copyright 2023 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	sipgotransport "github.com/livekit/sipgo/transport"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/redis"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/tracer/jaeger"
	"github.com/livekit/psrpc/pkg/bus/redisbus"
	"github.com/livekit/psrpc/pkg/middleware/otelpsrpc"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/errors"
	"github.com/livekit/sip/pkg/gatekeeper"
	h323call "github.com/livekit/sip/pkg/h323/call"
	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/registrar"
	"github.com/livekit/sip/pkg/sealer"
	"github.com/livekit/sip/pkg/service"
	"github.com/livekit/sip/pkg/sip"
	"github.com/livekit/sip/pkg/stats"
	"github.com/livekit/sip/version"
)

func main() {
	cmd := &cli.Command{
		Name:        "SIP",
		Usage:       "LiveKit SIP",
		Version:     version.Version,
		Description: "SIP connectivity for LiveKit",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "config",
				Usage:   "LiveKit SIP yaml config file",
				Sources: cli.EnvVars("SIP_CONFIG_FILE"),
			},
			&cli.StringFlag{
				Name:    "config-body",
				Usage:   "LiveKit SIP yaml config body",
				Sources: cli.EnvVars("SIP_CONFIG_BODY"),
			},
		},
		Action: runService,
	}

	if err := cmd.Run(context.Background(), os.Args); err != nil {
		fmt.Println(err)
	}
}

func runService(ctx context.Context, c *cli.Command) error {
	conf, err := getConfig(c, true)
	if err != nil {
		return err
	}
	log := logger.GetLogger()
	if conf.JaegerURL != "" {
		jaeger.Configure(ctx, conf.JaegerURL, conf.ServiceName)
	}

	rc, err := redis.GetRedisClient(conf.Redis)
	if err != nil {
		return err
	}

	bus := redisbus.New(rc, conf.PSRPC.BusOptions()...)
	psrpcClient, err := rpc.NewIOInfoClient(bus,
		otelpsrpc.ClientOptions(otelpsrpc.Config{}),
	)
	if err != nil {
		return err
	}

	stopChan := make(chan os.Signal, 1)
	signal.Notify(stopChan, syscall.SIGTERM, syscall.SIGQUIT)

	killChan := make(chan os.Signal, 1)
	signal.Notify(killChan, syscall.SIGINT)

	mon, err := stats.NewMonitor(conf)
	if err != nil {
		return err
	}

	// A per-process key: an authenticated retry must reach the server that sent the challenge.
	sealer, err := sealer.NewAESGCM([]string{rand.Text()})
	if err != nil {
		return err
	}
	if conf.Video.Enabled || conf.Registrar.Enabled {
		// sipgo refuses UDP requests over 1300 bytes (RFC 3261 §18.1.1 says to switch to TCP).
		// An INVITE offering video is larger, and an endpoint registered over UDP from behind
		// NAT can only be reached over UDP: send it anyway and let IP fragmentation carry it,
		// as SIP endpoints do with their own large offers.
		sipgotransport.UDPMTUSize = 65507
	}
	var (
		managerOpts []sip.CallManagerOption
		reg         *registrar.Registrar
	)
	if conf.Registrar.Enabled {
		reg, err = registrar.New(conf.Registrar, conf.NodeID, conf.ApiSecret, registrar.NewRedisStore(rc), log)
		if err != nil {
			return err
		}
		managerOpts = append(managerOpts, sip.WithRegistrar(reg))
		// Registered endpoints that keep a TCP/TLS connection open may only refresh their
		// registration on it: do not drop it as idle before their registration expires.
		idle := time.Duration(conf.Registrar.MaxExpires)*time.Second + time.Minute
		if sipgotransport.TCPReadTimeout != 0 && sipgotransport.TCPReadTimeout < idle {
			sipgotransport.TCPReadTimeout = idle
		}
		log.Infow("SIP registrar enabled", "domain", conf.Registrar.Domain, "aliases", conf.Registrar.Aliases, "authMode", conf.Registrar.Auth.Mode)
	}
	manager, err := sip.NewCallManager("", conf, log, mon, sealer, func(projectID string, _ *rpc.SIPCallObservability, _ *livekit.SIPCallInfo) sip.StateHandler {
		return sip.NewRPCStateHandler(psrpcClient)
	}, managerOpts...)
	if err != nil {
		return err
	}
	sipsrv, err := sip.NewService(conf, mon, log, manager)
	if err != nil {
		return err
	}
	svc := service.NewService(conf, log, sipsrv, sipsrv.Stop, sipsrv.ActiveCalls, psrpcClient, bus, mon)
	sipsrv.SetHandler(svc)

	if err = sipsrv.Start(); err != nil {
		return err
	}
	if reg != nil && conf.Registrar.H323.Enabled {
		gk, err := gatekeeper.New(reg, gatekeeper.NewRedisEndpointStore(rc), log)
		if err != nil {
			return err
		}
		var bind netip.Addr
		if conf.ListenIP != "" {
			if bind, err = netip.ParseAddr(conf.ListenIP); err != nil {
				return fmt.Errorf("listen_ip: %w", err)
			}
		}
		// Endpoints are told to reach the gatekeeper where they reach SIP.
		if err = gk.Start(bind, sipsrv.GetServiceConfig().SignalingIP); err != nil {
			return err
		}
		defer gk.Stop()

		if !conf.Registrar.H323.DisableCalls {
			// Registered H.323 endpoints call rooms: H.225.0 call signalling on the call port.
			l, err := h323call.Listen(net.JoinHostPort(conf.ListenIP, strconv.Itoa(conf.Registrar.H323.CallPort)), h323call.Config{
				Vendor:      h225.VendorIdentifier{ProductID: []byte("LiveKit SIP"), VersionID: []byte(version.Version)},
				DisplayName: conf.Registrar.Domain,
				// Callers that do not tunnel H.245 (Poly) connect to us for it.
				H245Bind:      conf.ListenIP,
				H245Advertise: sipsrv.GetServiceConfig().SignalingIP,
			}, log.WithComponent("h323"))
			if err != nil {
				return fmt.Errorf("h323 call signalling: %w", err)
			}
			defer l.Close()
			// Endpoints behind NAT connect to the call port for calls to them (H.460.18).
			l.OnFacility(gk.OnFacility)
			go func() {
				if err := manager.ServeH323(l, h323Directory{gk}); err != nil {
					log.Errorw("H.323 call signalling stopped", err)
				}
			}()
			log.Infow("H.323 calls enabled", "callSignal", l.Addr().String(), "advertised", gk.CallSignalAddress().String())
		}
	}

	go func() {
		select {
		case sig := <-stopChan:
			log.Infow("exit requested, finishing all SIP then shutting down", "signal", sig)
			svc.Stop(false)
		case sig := <-killChan:
			log.Infow("exit requested, stopping all SIP and shutting down", "signal", sig)
			svc.Stop(true)
		}
	}()

	return svc.Run()
}

// h323Directory is the gatekeeper, as the SIP service's H.323 calls use it.
type h323Directory struct {
	gk *gatekeeper.Server
}

func (d h323Directory) CallerOf(ctx context.Context, src netip.Addr, callID h225.GUID, endpointID string) (sip.H323Caller, bool) {
	c, ok := d.gk.CallerOf(ctx, src, callID, endpointID)
	return sip.H323Caller{EndpointID: c.EndpointID, Extension: c.Extension}, ok
}

func (d h323Directory) Reach(ctx context.Context, endpointID string, callID h225.GUID) (net.Conn, error) {
	return d.gk.Reach(ctx, endpointID, callID)
}

func (d h323Directory) CallSignalAddress() netip.AddrPort { return d.gk.CallSignalAddress() }

func getConfig(c *cli.Command, initialize bool) (*config.Config, error) {
	configFile := c.String("config")
	configBody := c.String("config-body")
	if configBody == "" {
		if configFile == "" {
			return nil, errors.ErrNoConfig
		}
		content, err := os.ReadFile(configFile)
		if err != nil {
			return nil, err
		}
		configBody = string(content)
	}

	conf, err := config.NewConfig(configBody)
	if err != nil {
		return nil, err
	}

	if initialize {
		err = conf.Init()
		if err != nil {
			return nil, err
		}
	}

	return conf, nil
}
