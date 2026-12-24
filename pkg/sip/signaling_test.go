package sip

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/g711"
	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/mediatransportutil/pkg/rtcconfig"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/psrpc"
	"github.com/livekit/sipgo"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/stats"
)

type sipUATestOption func(*sipUATest)

func withUATestBuffer(buffer uint) sipUATestOption {
	return func(s *sipUATest) {
		s.bufferSize = buffer
	}
}

func withUATestPort(port uint16) sipUATestOption {
	return func(s *sipUATest) {
		s.localAddr = netip.AddrPortFrom(s.localAddr.Addr(), port)
	}
}

func newUATest(t *testing.T, log logger.Logger, remote netip.AddrPort, options ...sipUATestOption) *sipUATest {
	t.Helper()

	ua := &sipUATest{
		log:        log,
		remoteAddr: remote,
		localAddr:  netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), 0),
	}
	for _, option := range options {
		option(ua)
	}
	ua.sinks = make(map[string]map[string]chan *sipUARequest)

	var err error
	ua.UA, err = sipgo.NewUA(
		sipgo.WithUserAgent("from@test"),
		sipgo.WithUserAgentLogger(slog.New(logger.ToSlogHandler(log))),
	)
	require.NoError(t, err)
	t.Cleanup(func() { ua.UA.Close() })

	ua.Server, err = sipgo.NewServer(ua.UA)
	require.NoError(t, err)
	ua.Server.OnNoRoute(ua.onRequest)
	t.Cleanup(func() { ua.Server.Close() })

	err = ua.serveTransport(t, "tcp")
	require.NoError(t, err)
	err = ua.serveTransport(t, "udp")
	require.NoError(t, err)

	// Should be after serveTransport to know the local port for sure
	ua.Client, err = sipgo.NewClient(ua.UA)
	require.NoError(t, err)
	t.Cleanup(func() { ua.Client.Close() })

	t.Cleanup(ua.CloseSinks)
	return ua
}

type sipUARequest struct {
	req *sip.Request
	tx  sip.ServerTransaction
}

type sipUATest struct {
	bufferSize uint
	log        logger.Logger

	mu    sync.Mutex
	sinks map[string]map[string]chan *sipUARequest

	UA     *sipgo.UserAgent
	Server *sipgo.Server
	Client *sipgo.Client

	remoteAddr netip.AddrPort // Address of the server under test (INVITE Request-URI / destination)
	localAddr  netip.AddrPort // Address where this UA's sipgo.Server listens (TCP/UDP)
}

func (s *sipUATest) onRequest(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction) {
	method := req.Method.String()
	var callID string
	if hdr := req.CallID(); hdr != nil {
		callID = hdr.Value()
	}
	var cseq uint32
	if hdr := req.CSeq(); hdr != nil {
		cseq = hdr.SeqNo
	}
	var toTag string
	if hdr := req.To(); hdr != nil {
		toTag = hdr.Params.GetOr("tag", "")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	dialogMethods, ok := s.sinks[toTag]
	if !ok {
		dialogMethods, ok = s.sinks[""]
	}
	if !ok {
		s.log.Infow("No listeners found, ignoring", "callID", callID, "cseq", cseq, "method", method, "toTag", toTag)
		return
	}

	ch, ok := dialogMethods[method]
	if !ok {
		ch, ok = dialogMethods[""]
	}
	if !ok {
		s.log.Infow("No listeners found, ignoring", "callID", callID, "cseq", cseq, "method", method, "toTag", toTag)
		return
	}
	if ch == nil { // Closed, just stop
		return
	}
	msg := &sipUARequest{req: req, tx: tx}
	if s.bufferSize > 0 {
		select {
		case ch <- msg:
			// OK
		default:
			s.log.Infow("Request buffer full, dropping", "callID", callID, "cseq", cseq, "method", method)
		}
	} else {
		go func(msg *sipUARequest) {
			ch <- msg
		}(msg)
	}
}

func (s *sipUATest) serveTransport(t *testing.T, transport string) error {
	addr := s.localAddr.String()
	switch transport {
	case "tcp":
		tcpL, err := net.Listen("tcp", addr)
		require.NoError(t, err)
		if s.localAddr.Port() == 0 {
			tcpAddr, ok := tcpL.Addr().(*net.TCPAddr)
			if !ok {
				return errors.New("address is not a TCP address")
			}
			s.localAddr = netip.AddrPortFrom(netip.MustParseAddr(tcpAddr.IP.String()), uint16(tcpAddr.Port))
		}
		t.Cleanup(func() { tcpL.Close() })
		go func() {
			err := s.Server.ServeTCP(tcpL)
			if err != nil && !errors.Is(err, net.ErrClosed) {
				s.log.Errorw("sip TCP server failed", err, "transport", transport, "addr", addr)
			}
		}()
	case "udp":
		udpAddr := &net.UDPAddr{IP: s.localAddr.Addr().AsSlice(), Port: int(s.localAddr.Port())}
		udpConn, err := net.ListenUDP("udp", udpAddr)
		require.NoError(t, err)
		if s.localAddr.Port() == 0 {
			localAddr, ok := udpConn.LocalAddr().(*net.UDPAddr)
			if !ok {
				return errors.New("address is not a UDP address")
			}
			s.localAddr = netip.AddrPortFrom(netip.MustParseAddr(localAddr.IP.String()), uint16(localAddr.Port))
		}
		t.Cleanup(func() { udpConn.Close() })
		go func() {
			err := s.Server.ServeUDP(udpConn)
			if err != nil && !errors.Is(err, net.ErrClosed) {
				s.log.Errorw("sip UDP server failed", err, "transport", transport, "addr", addr)
			}
		}()
	}
	return nil
}

func (s *sipUATest) RegisterSink(localTag string, method string) <-chan *sipUARequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	dialogMethods, ok := s.sinks[localTag]
	if !ok {
		dialogMethods = make(map[string]chan *sipUARequest)
		s.sinks[localTag] = dialogMethods
	}
	sink, ok := dialogMethods[method]
	if !ok {
		sink = make(chan *sipUARequest, s.bufferSize)
		dialogMethods[method] = sink
	}
	return sink
}

func (s *sipUATest) UnregisterSink(localTag string, method string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	dialogMethods, ok := s.sinks[localTag]
	if !ok {
		return false
	}
	sink, ok := dialogMethods[method]
	if !ok {
		return false
	}
	close(sink)
	delete(dialogMethods, method)
	return true
}

func (s *sipUATest) CloseSinks() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for localTag, dialogMethods := range s.sinks {
		for method, sink := range dialogMethods {
			close(sink)
			delete(dialogMethods, method)
		}
		delete(s.sinks, localTag)
	}
}

func (s *sipUATest) Address() netip.AddrPort {
	return s.remoteAddr
}

func (s *sipUATest) LocalURI() *sip.Uri {
	return &sip.Uri{
		Scheme: "sip",
		Host:   s.localAddr.Addr().String(),
		Port:   int(s.localAddr.Port()),
	}
}

func (s *sipUATest) NewRequest(method sip.RequestMethod, fromUser string, toUser string, callID string, cseq uint32) *sip.Request {
	remoteURI := sip.Uri{Scheme: "sip", User: toUser, Host: s.remoteAddr.String()}
	localURI := sip.Uri{Scheme: "sip", User: fromUser, Host: s.localAddr.Addr().String(), Port: int(s.localAddr.Port())}

	req := sip.NewRequest(method, remoteURI)
	fromTag := sip.GenerateTagN(16)
	req.AppendHeader(&sip.FromHeader{
		Address: localURI,
		Params:  sip.HeaderParams{{K: "tag", V: fromTag}},
	})
	req.AppendHeader(&sip.ToHeader{
		Address: remoteURI,
	})
	req.AppendHeader(&sip.ContactHeader{
		Address: localURI,
	})
	callIDHdr := sip.CallIDHeader(callID)
	req.AppendHeader(&callIDHdr)
	req.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: method})
	req.SetDestination(s.remoteAddr.String())
	return req
}

func (s *sipUATest) TransactionRequest(t *testing.T, req *sip.Request, isFromUAC bool) *sip.Response {
	t.Helper()
	tx, err := s.Client.TransactionRequest(req)
	require.NoError(t, err)
	defer tx.Terminate()

	resp := getFinalResponseOrFail(t, nil, tx)
	if req.Method == sip.INVITE && resp.StatusCode < 300 {
		// Need to send ACK for 2xx INVITE, sipgo already sends ACK for 3xx+
		ack := sip.NewAckRequest(req, resp, nil)
		err = s.Client.WriteRequest(ack)
		require.NoError(t, err)
	}
	return resp
}

var index atomic.Int32

type sipUADialogTest struct {
	TestUA     *sipUATest
	isUAS      bool
	callID     string
	localUser  string
	remoteUser string
	localTag   string
	remoteTag  LocalTag
	localCseq  uint32
	remoteCseq uint32
	remoteSDP  []byte
	localSDP   []byte
	routeSet   []sip.Uri
}

func newTestCall(testUA *sipUATest, isUAS bool) *sipUADialogTest {
	i := index.Add(1)
	d := &sipUADialogTest{
		TestUA:     testUA,
		isUAS:      isUAS,
		callID:     fmt.Sprintf("callID-%d", i),
		localUser:  fmt.Sprintf("localTestUser-%d", i),
		remoteUser: fmt.Sprintf("remoteTestUser-%d", i),
		localTag:   fmt.Sprintf("localTestTag-%d", i),
		remoteTag:  "", // Needs to be set by remote
		localCseq:  1,
		remoteCseq: 0, // Needs to be set by remote
	}
	if isUAS {
		// sipUADialogTest generates CreateSipParticipantRequest, which needs the tag as input.
		d.remoteTag = LocalTag(fmt.Sprintf("remoteTestTag-%d", i))
	}
	return d
}

func (d *sipUADialogTest) SetRemoteTag(tag LocalTag) {
	d.remoteTag = tag
}

func (d *sipUADialogTest) SetRemoteSDP(sdp []byte) {
	d.remoteSDP = sdp
}

func (d *sipUADialogTest) SetLocalSDP(sdp []byte) {
	d.localSDP = sdp
}

func (d *sipUADialogTest) SetRouteSet(resp *sip.Response, isUAC bool) {
	rrHeaders := resp.GetHeaders("Record-Route")
	routeSet := make([]sip.Uri, 0, len(rrHeaders))
	for _, hdr := range rrHeaders {
		rr, ok := hdr.(*sip.RecordRouteHeader)
		if ok {
			routeSet = append(routeSet, rr.Address)
		}

	}
	if isUAC {
		slices.Reverse(routeSet)
	}
	d.routeSet = routeSet
}

func (d *sipUADialogTest) NewRequest(method sip.RequestMethod) *sip.Request {
	req := d.TestUA.NewRequest(method, d.localUser, d.remoteUser, d.callID, d.localCseq)
	d.localCseq++
	req.From().Params.Add("tag", string(d.localTag))
	if d.remoteTag != "" {
		req.To().Params.Add("tag", string(d.remoteTag))
	}
	if len(d.routeSet) > 0 {
		for _, uri := range d.routeSet {
			req.AppendHeader(&sip.RouteHeader{Address: uri})
		}
	}
	return req
}

func (d *sipUADialogTest) Invite(offer []byte) (*sip.Request, []byte, error) {
	if offer == nil {
		sdpOffer, err := sdp.NewOfferWith(defaultCodecs, d.TestUA.localAddr.Addr(), 0xB0B, sdp.EncryptionNone)
		if err != nil {
			return nil, nil, err
		}
		offer, err = sdpOffer.SDP.Marshal()
		if err != nil {
			return nil, nil, err
		}
	}
	req := d.NewRequest(sip.INVITE)
	req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	req.SetBody(offer)
	return req, offer, nil
}

func (d *sipUADialogTest) CreateSipParticipantRequest() *rpc.InternalCreateSIPParticipantRequest {
	req := MinimalCreateSIPParticipantRequest()
	req.CallTo = d.localUser
	req.Address = d.TestUA.localAddr.String()
	req.Number = d.remoteUser
	req.Hostname = d.TestUA.remoteAddr.Addr().String()
	req.SipCallId = string(d.remoteTag)
	return req
}

func (d *sipUADialogTest) TransactionRequest(t *testing.T, req *sip.Request) *sip.Response {
	return d.TestUA.TransactionRequest(t, req, !d.isUAS)
}

func (d *sipUADialogTest) RegisterRequestChannel(method string) <-chan *sipUARequest {
	return d.TestUA.RegisterSink(d.localTag, method)
}

func (d *sipUADialogTest) UnregisterRequestChannel(method string) {
	d.TestUA.UnregisterSink(d.localTag, method)
}

type serviceTest struct {
	TestUA  *sipUATest
	Server  *Server      // Processing inbound SIP
	Manager *callManager // Processing inbound calls
	Client  *Client      // Processing outbound calls
	Handler Handler
	Service *Service
	// ProjectID is the project of the outbound calls CreateOutboundCall creates.
	ProjectID string

	mu      sync.RWMutex
	Pending map[string]chan<- *sipUARequest
}

type serviceTestConfig struct {
	GetRoom GetRoomFunc
	// GetStateHandler overrides where CallState flushes go. Defaults to the
	// no-op RPC handler.
	GetStateHandler GetStateHandler
	// MediaProcessor is the handler's processor for the caller's audio.
	MediaProcessor msdk.PCM16Processor
	// ProjectID is the project of inbound calls the handler dispatches by
	// default, and of outbound calls CreateOutboundCall creates.
	ProjectID string
}

// NewServiceTest builds a test harness that fakes a remote SIP peer and liveKit
// services. It uses sipgo over local network to send and receive SIP messages.

// NOTE: Most tests should use this harness, with the following exceptions:
// 1. Next-hop routing. If a message would be sent to a destination we cannot intercept.
// 2. Noncompliant messages & behavior sipgo will not send or accept.
// In either one of these use cases, use NewTestSIP instead.
func NewServiceTest(t *testing.T, options *serviceTestConfig) *serviceTest {
	t.Helper()

	if options == nil {
		options = &serviceTestConfig{}
	}
	if options.GetRoom == nil {
		options.GetRoom = newTestRoomConfig(nil)
	}
	if options.GetStateHandler == nil {
		options.GetStateHandler = func(projectID string, _ *rpc.SIPCallObservability, _ *livekit.SIPCallInfo) StateHandler {
			return NewRPCStateHandler(&MockIOInfoClient{})
		}
	}

	sipPort := testSIPPort()
	loopback := netip.MustParseAddr("127.0.0.1")

	conf := &config.Config{
		NodeID:             "test-node",
		MaxCpuUtilization:  1, // healthy before the first CPU sample, a second in
		SIPPort:            sipPort,
		SIPPortListen:      sipPort,
		RTPPort:            rtcconfig.PortRange{Start: testPortRTPMin, End: testPortRTPMax},
		SIPRingingInterval: time.Second,
		// wsUrl:              "ws://localhost:7880",
		// ApiKey:             "test",
		// ApiSecret:          strings.Repeat("k", 32),
	}
	mon, err := stats.NewMonitor(conf)
	require.NoError(t, err)
	require.NoError(t, mon.Start(conf), "start monitor so metrics (e.g. inviteReqRaw) are registered")
	t.Cleanup(func() { mon.Stop() })
	require.Equal(t, stats.HealthOK, mon.Health(), "monitor should be healthy")
	log := logger.NewTestLogger(t)

	cli := NewClient(conf, log)
	srv := NewServer(conf, log)
	require.NotNil(t, srv)

	sconf := &ServiceConfig{
		SignalingIP:      loopback,
		SignalingIPLocal: loopback,
		MediaIP:          loopback,
	}

	manager := newCallManager(
		srv,
		cli,
		"",
		conf,
		sconf,
		log,
		mon,
		newTestNonces(t),
		options.GetStateHandler,
		WithGetRoom(options.GetRoom),
	)

	handler := &TestHandler{MediaProcessor: options.MediaProcessor, ProjectID: options.ProjectID}

	err = srv.Start(nil, sconf, nil, manager)
	require.NoError(t, err)
	t.Cleanup(srv.Stop)
	manager.SetHandler(handler)

	err = cli.Start(nil, sconf)
	require.NoError(t, err)
	t.Cleanup(cli.Stop)
	t.Cleanup(manager.Stop)

	addr := netip.AddrPortFrom(loopback, uint16(sipPort))

	service := &Service{
		conf:    conf,
		log:     log,
		mon:     mon,
		cli:     cli,
		srv:     srv,
		manager: manager,
	}
	s := &serviceTest{
		TestUA:  newUATest(t, srv.log, addr, withUATestBuffer(64)),
		Server:  srv,
		Manager: manager,
		Client:  cli,
		Handler: handler,
		Service: service,
		Pending: make(map[string]chan<- *sipUARequest),
	}
	s.ProjectID = options.ProjectID
	sink := s.TestUA.RegisterSink("", "INVITE")
	t.Cleanup(func() {
		s.TestUA.UnregisterSink("", "INVITE")
	})
	wg := sync.WaitGroup{}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(wg.Wait)
	t.Cleanup(cancel)
	wg.Go(func() {
		s.handleInvites(ctx, sink)
	})
	return s
}

func (st *serviceTest) handleInvites(ctx context.Context, pending <-chan *sipUARequest) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-pending:
			if !ok {
				st.TestUA.log.Infow("pending channel closed")
				return
			}
			if msg == nil || msg.req == nil {
				st.TestUA.log.Infow("nil message", "request", msg)
				continue
			}
			fromHeader := msg.req.From()
			if fromHeader == nil {
				st.TestUA.log.Infow("from header is nil", "request", msg.req)
				continue
			}
			remoteTag := fromHeader.Params.GetOr("tag", "")
			if remoteTag == "" {
				st.TestUA.log.Infow("remote tag is empty", "request", msg.req)
				continue
			}
			st.mu.RLock()
			ch, ok := st.Pending[remoteTag]
			st.mu.RUnlock()
			if !ok {
				st.TestUA.log.Infow("pending channel not found", "remoteTag", remoteTag)
				continue
			}
			select {
			case ch <- msg:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (st *serviceTest) Address() string {
	return st.TestUA.Address().String()
}

type createCallTestOption func(req *sip.Request, resp *sip.Response)

func withTestHeaders(headers ...sip.Header) createCallTestOption {
	return func(req *sip.Request, resp *sip.Response) {
		if req != nil {
			for _, header := range headers {
				req.AppendHeader(sip.HeaderClone(header))
			}
		}
	}
}

func (st *serviceTest) CreateInboundCall(t *testing.T, opts ...createCallTestOption) (*sipUADialogTest, *inboundCall) {
	t.Helper()

	call := newTestCall(st.TestUA, false)
	req, localSDP, err := call.Invite(nil)
	require.NoError(t, err)
	for _, opt := range opts {
		opt(req, nil)
	}
	call.SetLocalSDP(localSDP)
	resp := st.TestUA.TransactionRequest(t, req, true)
	require.Equal(t, sip.StatusCode(200), resp.StatusCode, "Expecting 200 OK")
	remoteTag, ok := resp.To().Params.Get("tag")
	require.True(t, ok, "remote tag should be present")
	call.SetRemoteTag(LocalTag(remoteTag))
	call.SetRemoteSDP(resp.Body())
	call.SetRouteSet(resp, true)
	t.Cleanup(func() {
		bye := call.NewRequest(sip.BYE)
		st.TestUA.TransactionRequest(t, bye, true)
	})

	st.Manager.cmu.RLock()
	defer st.Manager.cmu.RUnlock()
	ic, ok := st.Manager.byLocalTag[call.remoteTag]
	require.True(t, ok, "call should be registered")

	t.Logf("inbound call: %+v", call)
	return call, ic
}

// CreateOutboundCall registers a fake outbound call so that a re-INVITE with the given localTag (To tag)
// is accepted as outbound reinvite and answered with sdpOffer.
func (st *serviceTest) CreateOutboundCall(t *testing.T, opts ...createCallTestOption) (*sipUADialogTest, *outboundCall, *sip.Request) {
	t.Helper()

	call := newTestCall(st.TestUA, true)
	req := call.CreateSipParticipantRequest()
	req.ProjectId = st.ProjectID
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	inviteCh := make(chan *sipUARequest, 1)
	st.mu.Lock()
	st.Pending[string(call.remoteTag)] = inviteCh
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		delete(st.Pending, string(call.remoteTag))
		st.mu.Unlock()
	}()

	_, err := st.Manager.CreateSIPParticipant(ctx, req)
	require.NoError(t, err)

	var reqSink <-chan *sipUARequest
	select {
	case msg := <-inviteCh:
		require.NotNil(t, msg, "unexpected nil message")

		require.Equal(t, string(call.remoteTag), msg.req.From().Params.GetOr("tag", ""), "remote tag should be the same")
		require.Equal(t, call.remoteUser, msg.req.From().Address.User, "remote user should be the same")
		require.Equal(t, call.localUser, msg.req.To().Address.User, "local user should be the same")

		for _, opt := range opts {
			opt(msg.req, nil) // Simulate added headers
		}

		offer, err := sdp.ParseOfferWith(defaultCodecs, msg.req.Body())
		require.NoError(t, err)
		sdpAnswer, _, err := offer.Answer(netip.MustParseAddr("4.3.2.1"), 0xB00, sdp.EncryptionNone)
		require.NoError(t, err)
		answerBytes, err := sdpAnswer.SDP.Marshal()
		require.NoError(t, err)
		resp := sip.NewResponseFromRequest(msg.req, sip.StatusOK, "OK", answerBytes)
		resp.To().Params.Add("tag", call.localTag)

		call.callID = msg.req.CallID().Value()
		call.remoteCseq = msg.req.CSeq().SeqNo
		call.SetRemoteSDP(msg.req.Body())
		call.SetLocalSDP(resp.Body())
		call.SetRouteSet(resp, false)
		reqSink = st.TestUA.RegisterSink(call.localTag, "")
		err = msg.tx.Respond(resp)
		require.NoError(t, err)
	case <-ctx.Done():
		require.Fail(t, "timeout waiting for invite")
	}

	var ackReq *sip.Request
	select {
	case msg := <-reqSink:
		require.NotNil(t, msg, "unexpected nil message")
		require.Equal(t, string(sip.ACK), string(msg.req.Method), "Expecting ACK")
		require.Equal(t, call.remoteCseq, msg.req.CSeq().SeqNo, "remote cseq should be the same")
		ackReq = msg.req
	case <-ctx.Done():
		require.Fail(t, "timeout waiting for ACK")
	}
	t.Cleanup(func() {
		bye := call.NewRequest(sip.BYE)
		st.TestUA.TransactionRequest(t, bye, false)
	})

	st.Manager.cmu.RLock()
	defer st.Manager.cmu.RUnlock()
	oc, ok := st.Manager.activeCalls[call.remoteTag]
	require.True(t, ok, "call should be registered")

	t.Logf("outbound call: %+v", call)
	return call, oc, ackReq
}

func lookupCall(t *testing.T, st *serviceTest, call *sipUADialogTest) (RoomInterface, MediaPort) {
	t.Helper()
	st.Manager.cmu.RLock()
	ic := st.Manager.byLocalTag[call.remoteTag]
	st.Manager.cmu.RUnlock()
	if ic != nil {
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond, "inbound call should become active")
		return ic.lkRoom, ic.media
	}
	st.Manager.cmu.RLock()
	oc := st.Manager.activeCalls[call.remoteTag]
	st.Manager.cmu.RUnlock()
	require.NotNil(t, oc, "call should be registered as inbound or outbound")
	require.Eventually(t, oc.started.IsBroken, 5*time.Second, 10*time.Millisecond, "outbound call should become active")
	return oc.lkRoom, oc.media
}

func getMediaPort(t *testing.T, m MediaPort) *mediaPort {
	t.Helper()
	port, ok := m.(*mediaPort)
	require.True(t, ok, "media port should be a *mediaPort")
	return port
}

func getMediaPortRemoteAddr(t *testing.T, m MediaPort) netip.AddrPort {
	t.Helper()
	port := getMediaPort(t, m)
	dst := port.port.dst.Load()
	require.NotNil(t, dst, "destination should be set")
	return *dst
}

func getRoomAudioOut(t *testing.T, room RoomInterface) *msdk.WriteCloserSwitch[msdk.PCM16Sample] {
	t.Helper()
	tr, ok := room.(*testRoom)
	require.True(t, ok, "room should be a *testRoom")
	return tr.room.outboundAudio
}

// requireReinviteCodecChange re-INVITEs with an offer for another codec, then
// with the original offer, and checks that each answer and the media follow.
func requireReinviteCodecChange(t *testing.T, st *serviceTest, call *sipUADialogTest, m MediaPort, inbound bool) {
	t.Helper()
	initialSDP, err := m.GetLocalSDP()
	require.NoError(t, err)
	initialCodec := m.NegotiatedAudio().Info.SDPFullName()
	initialRemote := getMediaPortRemoteAddr(t, m)

	updatedRemote := netip.MustParseAddrPort("9.8.7.6:12345")
	req, _, err := call.Invite(incompatibleCodecOffer(t, updatedRemote, m))
	require.NoError(t, err)
	resp := st.TestUA.TransactionRequest(t, req, inbound)
	require.Equal(t, sip.StatusCode(200), resp.StatusCode, "codec-changing re-INVITE should get 200 OK")
	newCodec := answerCodec(t, resp.Body())
	require.NotEqual(t, initialCodec, newCodec, "the answer must use the re-offered codec")
	require.Equal(t, newCodec, m.NegotiatedAudio().Info.SDPFullName(), "media must use the answered codec")
	require.Equal(t, updatedRemote, getMediaPortRemoteAddr(t, m))
	local, err := m.GetLocalSDP()
	require.NoError(t, err)
	require.Equal(t, resp.Body(), local, "the answer becomes the local SDP")

	// Back to the original offer.
	req, _, err = call.Invite(call.localSDP)
	require.NoError(t, err)
	resp = st.TestUA.TransactionRequest(t, req, inbound)
	require.Equal(t, sip.StatusCode(200), resp.StatusCode, "original offer should still be accepted")
	require.NotEqual(t, initialSDP, resp.Body(), "a changed answer is a new SDP version")
	require.Equal(t, initialCodec, answerCodec(t, resp.Body()))
	require.Equal(t, initialCodec, m.NegotiatedAudio().Info.SDPFullName())
	require.Equal(t, initialRemote, getMediaPortRemoteAddr(t, m))
}

// requireStaleReinviteRejected sends two re-INVITEs out of order: the newer one
// changes the codec and the address, and the older one, which arrives late, gets
// a 500 and must not undo them.
func requireStaleReinviteRejected(t *testing.T, st *serviceTest, call *sipUADialogTest, m MediaPort, inbound bool) {
	t.Helper()
	stale, _, err := call.Invite(call.localSDP)
	require.NoError(t, err)
	updatedRemote := netip.MustParseAddrPort("9.8.7.6:12345")
	newer, _, err := call.Invite(incompatibleCodecOffer(t, updatedRemote, m))
	require.NoError(t, err)

	resp := st.TestUA.TransactionRequest(t, newer, inbound)
	require.Equal(t, sip.StatusCode(200), resp.StatusCode)
	newCodec := m.NegotiatedAudio().Info.SDPFullName()

	resp = st.TestUA.TransactionRequest(t, stale, inbound)
	require.Equal(t, sip.StatusInternalServerError, resp.StatusCode, "an out of order re-INVITE must be rejected")
	require.Equal(t, newCodec, m.NegotiatedAudio().Info.SDPFullName(), "a stale re-INVITE must not change the codec")
	require.Equal(t, updatedRemote, getMediaPortRemoteAddr(t, m), "a stale re-INVITE must not change the RTP destination")
}

// requireReinviteRetransmitAccepted sends the same codec-changing re-INVITE twice,
// as a peer does when our 200 OK is lost, and expects the same answer both times.
func requireReinviteRetransmitAccepted(t *testing.T, st *serviceTest, call *sipUADialogTest, m MediaPort, inbound bool) {
	t.Helper()
	req, _, err := call.Invite(incompatibleCodecOffer(t, netip.MustParseAddrPort("9.8.7.6:12345"), m))
	require.NoError(t, err)
	first := st.TestUA.TransactionRequest(t, req, inbound)
	require.Equal(t, sip.StatusCode(200), first.StatusCode)
	codec := m.NegotiatedAudio().Info.SDPFullName()

	again := st.TestUA.TransactionRequest(t, req, inbound)
	require.Equal(t, sip.StatusCode(200), again.StatusCode, "a retransmitted re-INVITE must be answered again")
	require.Equal(t, first.Body(), again.Body(), "a retransmission must get the same answer")
	require.Equal(t, codec, m.NegotiatedAudio().Info.SDPFullName())
}

// requireOverlappingReinviteRejected sends a re-INVITE while another one is
// being answered (busy is set), and expects a 500 with a Retry-After of 0 to 10
// seconds that changes nothing. Once busy clears, the next re-INVITE is answered.
func requireOverlappingReinviteRejected(t *testing.T, st *serviceTest, call *sipUADialogTest, m MediaPort, inbound bool, busy *atomic.Bool) {
	t.Helper()
	codec := m.NegotiatedAudio().Info.SDPFullName()
	busy.Store(true)
	req, _, err := call.Invite(incompatibleCodecOffer(t, netip.MustParseAddrPort("9.8.7.6:12345"), m))
	require.NoError(t, err)
	resp := st.TestUA.TransactionRequest(t, req, inbound)
	busy.Store(false)
	require.Equal(t, sip.StatusInternalServerError, resp.StatusCode, "an overlapping re-INVITE must be rejected")
	retry := resp.GetHeader("Retry-After")
	require.NotNil(t, retry, "RFC 3261 section 14.2 asks for a Retry-After")
	sec, err := strconv.Atoi(retry.Value())
	require.NoError(t, err)
	require.True(t, sec >= 0 && sec <= 10, "Retry-After %d is not in 0..10", sec)
	require.Equal(t, codec, m.NegotiatedAudio().Info.SDPFullName(), "a rejected re-INVITE must not change the codec")

	req, _, err = call.Invite(call.localSDP)
	require.NoError(t, err)
	resp = st.TestUA.TransactionRequest(t, req, inbound)
	require.Equal(t, sip.StatusCode(200), resp.StatusCode)
}

// requireLateOfferReinvite sends a re-INVITE without an offer. The 200 OK must
// carry an offer, and the answer in the ACK, which moves the RTP address, must
// be applied (RFC 3261 section 14.1, RFC 3264).
func requireLateOfferReinvite(t *testing.T, st *serviceTest, call *sipUADialogTest, m MediaPort) {
	t.Helper()
	req := call.NewRequest(sip.INVITE) // no body, no Content-Type
	tx, err := st.TestUA.Client.TransactionRequest(req)
	require.NoError(t, err)
	defer tx.Terminate()
	resp := getFinalResponseOrFail(t, nil, tx)
	require.Equal(t, sip.StatusCode(200), resp.StatusCode, "a re-INVITE without an offer should get 200 OK")
	offer := requireOffer(t, resp)

	updatedRemote := netip.MustParseAddrPort("9.8.7.6:23456")
	answer, _, err := offer.Answer(updatedRemote.Addr(), int(updatedRemote.Port()), sdp.EncryptionNone)
	require.NoError(t, err)
	body, err := answer.SDP.Marshal()
	require.NoError(t, err)
	ack := sip.NewAckRequest(req, resp, body)
	ack.AppendHeader(sip.NewHeader("Content-Type", contentTypeSDP))
	require.NoError(t, st.TestUA.Client.WriteRequest(ack))

	require.Eventually(t, func() bool {
		return getMediaPortRemoteAddr(t, m) == updatedRemote
	}, 2*time.Second, 10*time.Millisecond, "the answer in the ACK must be applied")
}

// incompatibleCodecOffer builds an SDP offer whose only audio codec is not the
// one already negotiated on m.
func incompatibleCodecOffer(t *testing.T, addr netip.AddrPort, m MediaPort) []byte {
	t.Helper()
	codecSet := testCodecSet(g711.ULawSDPNameOnly)
	ngotiated := m.NegotiatedAudio()
	require.NotNil(t, ngotiated, "media must already be negotiated")
	if ngotiated.Info.SDPFullName() == g711.ULawSDPNameAndRate {
		codecSet = testCodecSet(g711.ALawSDPNameOnly)
	}
	sdpOffer, err := sdp.NewOfferWith(codecSet, addr.Addr(), int(addr.Port()), sdp.EncryptionNone)
	require.NoError(t, err)
	offer, err := sdpOffer.SDP.Marshal()
	require.NoError(t, err)
	return offer
}

func TestReinvite(t *testing.T) {
	st := NewServiceTest(t, nil)
	t.Run("inbound", func(t *testing.T) {
		t.Parallel()
		t.Run("normal", func(t *testing.T) {
			t.Parallel()
			call, ic := st.CreateInboundCall(t)
			serverLocalSDP := call.remoteSDP

			// Re-INVITE
			req, _, err := call.Invite(call.localSDP)
			require.NoError(t, err)
			resp := st.TestUA.TransactionRequest(t, req, true)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "Expecting 200 OK")
			require.Equal(t, serverLocalSDP, resp.Body(), "reinvite 200 OK should return server local SDP")

			// Re-INVITE with new offer
			newOffer, err := sdp.NewOfferWith(defaultCodecs, netip.MustParseAddr("9.8.7.6"), 12345, sdp.EncryptionNone)
			require.NoError(t, err)
			newOfferBytes, err := newOffer.SDP.Marshal()
			require.NoError(t, err)
			req, _, err = call.Invite(newOfferBytes)
			require.NoError(t, err)
			resp = st.TestUA.TransactionRequest(t, req, true)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "reinvite for outbound call should get 200 OK")
			require.Equal(t, serverLocalSDP, resp.Body(), "reinvite 200 OK should return server local SDP")

			// After the re-INVITE with new offer, the media port destination must be updated.
			require.Equal(t, newOffer.Addr, getMediaPortRemoteAddr(t, ic.media), "re-INVITE should redirect RTP to the new remote address")
		})

		t.Run("miss", func(t *testing.T) {
			t.Parallel()
			call, _ := st.CreateInboundCall(t)
			serverLocalSDP := call.remoteSDP

			// Re-INVITE
			req, _, err := call.Invite(call.localSDP)
			require.NoError(t, err)
			resp := st.TestUA.TransactionRequest(t, req, true)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "reinvite for outbound call should get 200 OK")
			require.Equal(t, serverLocalSDP, resp.Body(), "reinvite 200 OK should return server local SDP")

			// re-INVITE with different tag
			oldTag := call.remoteTag
			call.remoteTag = "miss-" + call.remoteTag
			t.Cleanup(func() {
				req := call.NewRequest(sip.BYE)
				st.TestUA.TransactionRequest(t, req, true)
				call.remoteTag = oldTag
			})
			req, _, err = call.Invite(call.localSDP)
			require.NoError(t, err)
			resp = st.TestUA.TransactionRequest(t, req, true)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "reinvite for outbound call should get 200 OK")
			require.NotEqual(t, serverLocalSDP, resp.Body(), "reinvite for new call should return new server local SDP")
		})

		t.Run("no_body", func(t *testing.T) {
			t.Parallel()
			call, ic := st.CreateInboundCall(t)
			serverLocalSDP := call.remoteSDP
			initialRemote := getMediaPortRemoteAddr(t, ic.media)

			// Re-INVITE with no SDP body — destination must not change.
			req := call.NewRequest(sip.INVITE) // no body, no Content-Type
			resp := st.TestUA.TransactionRequest(t, req, true)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "body-less re-INVITE should still get 200 OK")
			require.Equal(t, serverLocalSDP, resp.Body(), "body-less re-INVITE should return server local SDP")
			require.Equal(t, initialRemote, getMediaPortRemoteAddr(t, ic.media), "body-less re-INVITE must not change RTP destination")
		})

		t.Run("codec_change", func(t *testing.T) {
			t.Parallel()
			call, ic := st.CreateInboundCall(t)
			requireReinviteCodecChange(t, st, call, ic.media, true)
		})

		t.Run("out_of_order", func(t *testing.T) {
			t.Parallel()
			call, ic := st.CreateInboundCall(t)
			requireStaleReinviteRejected(t, st, call, ic.media, true)
		})

		t.Run("retransmission", func(t *testing.T) {
			t.Parallel()
			call, ic := st.CreateInboundCall(t)
			requireReinviteRetransmitAccepted(t, st, call, ic.media, true)
		})

		t.Run("late_offer", func(t *testing.T) {
			t.Parallel()
			call, ic := st.CreateInboundCall(t)
			requireLateOfferReinvite(t, st, call, ic.media)
		})

		t.Run("overlapping", func(t *testing.T) {
			t.Parallel()
			call, ic := st.CreateInboundCall(t)
			requireOverlappingReinviteRejected(t, st, call, ic.media, true, &ic.reinviting)
		})
	})
	t.Run("outbound", func(t *testing.T) {
		t.Parallel()
		t.Run("normal", func(t *testing.T) {
			t.Parallel()
			call, oc, _ := st.CreateOutboundCall(t)
			serverLocalSDP, err := oc.media.GetLocalSDP()
			require.NoError(t, err)
			require.NotEqual(t, call.localSDP, serverLocalSDP, "local and remote SDP should be different")

			// Re-INVITE
			req, _, err := call.Invite(call.localSDP)
			require.NoError(t, err)
			resp := st.TestUA.TransactionRequest(t, req, false)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "reinvite for outbound call should get 200 OK")
			require.Equal(t, serverLocalSDP, resp.Body(), "reinvite 200 OK should return server local SDP")

			// Re-INVITE with new offer
			newOffer, err := sdp.NewOfferWith(defaultCodecs, netip.MustParseAddr("9.8.7.6"), 12345, sdp.EncryptionNone)
			require.NoError(t, err)
			newOfferBytes, err := newOffer.SDP.Marshal()
			require.NoError(t, err)
			req, _, err = call.Invite(newOfferBytes)
			require.NoError(t, err)
			resp = st.TestUA.TransactionRequest(t, req, false)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "reinvite for outbound call should get 200 OK")
			require.Equal(t, serverLocalSDP, resp.Body(), "reinvite 200 OK should return server local SDP")

			// After the re-INVITE with new offer, the media port destination must be updated.
			require.Equal(t, newOffer.Addr, getMediaPortRemoteAddr(t, oc.media), "re-INVITE should redirect outbound call RTP to the new remote address")
		})

		t.Run("no_body", func(t *testing.T) {
			t.Parallel()
			call, oc, _ := st.CreateOutboundCall(t)
			serverLocalSDP, err := getMediaPort(t, oc.media).GetLocalSDP()
			require.NoError(t, err)
			initialRemote := getMediaPortRemoteAddr(t, oc.media)

			// Re-INVITE with no SDP body — destination must not change.
			req := call.NewRequest(sip.INVITE) // no body, no Content-Type
			resp := st.TestUA.TransactionRequest(t, req, false)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "body-less re-INVITE should still get 200 OK")
			require.Equal(t, serverLocalSDP, resp.Body(), "body-less re-INVITE should return server local SDP")
			require.Equal(t, initialRemote, getMediaPortRemoteAddr(t, oc.media), "body-less re-INVITE must not change RTP destination")
		})

		t.Run("miss", func(t *testing.T) {
			t.Parallel()
			call, oc, _ := st.CreateOutboundCall(t)
			serverLocalSDP, err := getMediaPort(t, oc.media).GetLocalSDP()
			require.NoError(t, err)

			// Re-INVITE
			req, _, err := call.Invite(call.localSDP)
			require.NoError(t, err)
			resp := st.TestUA.TransactionRequest(t, req, false)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "reinvite for outbound call should get 200 OK")
			require.Equal(t, serverLocalSDP, resp.Body(), "reinvite 200 OK should return server local SDP")

			// re-INVITE with different tag
			call.remoteTag = "miss-" + call.remoteTag
			req, _, err = call.Invite(call.localSDP)
			require.NoError(t, err)
			resp = st.TestUA.TransactionRequest(t, req, false)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "reinvite for outbound call should get 200 OK")
			require.NotEqual(t, serverLocalSDP, resp.Body(), "reinvite for new call should return new server local SDP")
		})

		t.Run("codec_change", func(t *testing.T) {
			t.Parallel()
			call, oc, _ := st.CreateOutboundCall(t)
			requireReinviteCodecChange(t, st, call, oc.media, false)
		})

		t.Run("out_of_order", func(t *testing.T) {
			t.Parallel()
			call, oc, _ := st.CreateOutboundCall(t)
			requireStaleReinviteRejected(t, st, call, oc.media, false)
		})

		t.Run("retransmission", func(t *testing.T) {
			t.Parallel()
			call, oc, _ := st.CreateOutboundCall(t)
			requireReinviteRetransmitAccepted(t, st, call, oc.media, false)
		})

		t.Run("late_offer", func(t *testing.T) {
			t.Parallel()
			call, oc, _ := st.CreateOutboundCall(t)
			requireLateOfferReinvite(t, st, call, oc.media)
		})

		t.Run("overlapping", func(t *testing.T) {
			t.Parallel()
			call, oc, _ := st.CreateOutboundCall(t)
			requireOverlappingReinviteRejected(t, st, call, oc.media, false, &oc.reinviting)
		})
	})
}

func TestTransfer(t *testing.T) {
	t.Parallel()
	const referTo = "tel:+15551234567"
	st := NewServiceTest(t, nil)

	expectHeaders := func(referTo string, headers map[string]string) []sip.Header {
		expected := []sip.Header{sip.NewHeader("Refer-To", fmt.Sprintf("<%s>", referTo))}
		for name, value := range headers {
			expected = append(expected, sip.NewHeader(name, value))
		}
		return expected
	}

	handleRefer := func(t *testing.T, ctx context.Context, refChan <-chan *sipUARequest, call *sipUADialogTest, referStatus int, validateHeaders []sip.Header) error {
		t.Helper()
		select {
		case <-ctx.Done():
			return fmt.Errorf("test aborted without receiving a REFER request: %v", ctx.Err())
		case msg := <-refChan:
			require.NotNil(t, msg)
			require.Equal(t, sip.REFER, msg.req.Method)
			require.Equal(t, call.localTag, msg.req.To().Params.GetOr("tag", ""))
			for _, expectedHeader := range validateHeaders {
				reqHeaders := msg.req.GetHeaders(expectedHeader.Name())
				found := false
				for _, reqHeader := range reqHeaders {
					if reqHeader.Value() == expectedHeader.Value() {
						found = true
						break
					}
				}
				require.True(t, found, "REFER request should contain the expected header %s: %s, instead got: %v", expectedHeader.Name(), expectedHeader.Value(), reqHeaders)
			}
			t.Logf("Received REFER request, responding REFER-%d %s", referStatus, sipStatus(referStatus))
			resp := sip.NewResponseFromRequest(msg.req, referStatus, sipStatus(referStatus), nil)
			return msg.tx.Respond(resp)
		}
	}

	type notifyOption func(*sip.Request)

	withSipfrag := func(status int) notifyOption {
		return func(req *sip.Request) {
			req.AppendHeader(sip.NewHeader("Content-Type", "message/sipfrag"))
			req.SetBody([]byte(sip.NewResponse(status, sipStatus(status)).String()))
		}
	}

	withSubState := func(state string) notifyOption {
		return func(req *sip.Request) {
			req.AppendHeader(sip.NewHeader("Subscription-State", state))
		}
	}

	// sendNotifyRaw sends a single NOTIFY built from opts and asserts we answer
	// it 2xx. Without withSipfrag it carries no body, which a provider is
	// allowed to do for the NOTIFY that terminates the subscription.
	sendNotifyRaw := func(t *testing.T, ctx context.Context, call *sipUADialogTest, opts ...notifyOption) error {
		t.Helper()
		select {
		case <-ctx.Done():
			return fmt.Errorf("test aborted before sending NOTIFY: %v", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
		notifyReq := call.NewRequest(sip.NOTIFY)
		notifyReq.AppendHeader(sip.NewHeader("Event", "refer"))
		for _, opt := range opts {
			opt(notifyReq)
		}
		notifyResp := call.TransactionRequest(t, notifyReq)
		t.Logf("Received NOTIFY-%d %s response", notifyResp.StatusCode, notifyResp.Reason)
		require.Equal(t, 200, notifyResp.StatusCode, "Expecting 200 OK response to NOTIFY")
		return nil
	}

	sendNotify := func(t *testing.T, ctx context.Context, call *sipUADialogTest, notifyStatuses []int) error {
		t.Helper()
		require.NotEmpty(t, notifyStatuses)
		for i, status := range notifyStatuses {
			t.Logf("Sending NOTIFY request carrying INVITE-%d response", status)
			if err := sendNotifyRaw(t, ctx, call, withSipfrag(status)); err != nil {
				return fmt.Errorf("failed to send remaining %d NOTIFY requests: %w", len(notifyStatuses)-i, err)
			}
		}
		t.Log("All NOTIFY requests sent")
		return nil
	}

	handleBye := func(t *testing.T, ctx context.Context, reqChan <-chan *sipUARequest, call *sipUADialogTest) error {
		// This will receive the BYE request, respond with 200 OK.
		t.Helper()
		select {
		case <-ctx.Done():
			return fmt.Errorf("test aborted without receiving a BYE request: %v", ctx.Err())
		case msg := <-reqChan:
			require.NotNil(t, msg)
			require.Equal(t, sip.BYE, msg.req.Method)
			require.Equal(t, call.localTag, msg.req.To().Params.GetOr("tag", ""))
			t.Logf("Received BYE")
			resp := sip.NewResponseFromRequest(msg.req, 200, sipStatus(200), nil)
			return msg.tx.Respond(resp)
		}
	}

	sendBye := func(t *testing.T, call *sipUADialogTest) error {
		t.Helper()
		t.Logf("Sending BYE")
		resp := call.TransactionRequest(t, call.NewRequest(sip.BYE))
		t.Logf("Received BYE-%d %s response", resp.StatusCode, resp.Reason)
		require.Equal(t, sip.StatusCode(200), resp.StatusCode, "Expecting BYE-200 OK")
		return nil
	}

	type transferAPIResult struct {
		resp *rpc.InternalTransferSIPParticipantResponse
		err  error
	}

	startTransferFull := func(t *testing.T, ctx context.Context, st *serviceTest, call *sipUADialogTest, to string, headers map[string]string, dialtone livekit.SIPDialtone) <-chan transferAPIResult {
		t.Helper()
		done := make(chan transferAPIResult, 1)
		go func() {
			defer close(done)
			transferReq := &rpc.InternalTransferSIPParticipantRequest{
				SipCallId:  string(call.remoteTag),
				TransferTo: to,
				Headers:    headers,
				Dialtone:   dialtone,
			}
			if deadline, ok := ctx.Deadline(); ok {
				transferReq.RingingTimeout = durationpb.New(time.Until(deadline) + (5 * time.Millisecond))
			}
			resp, err := st.Service.TransferSIPParticipant(ctx, transferReq)
			done <- transferAPIResult{resp: resp, err: err}
		}()
		return done
	}

	// startTransfer reports only the error, which is all most subtests care about.
	startTransfer := func(t *testing.T, ctx context.Context, st *serviceTest, call *sipUADialogTest, to string, headers map[string]string, dialtone livekit.SIPDialtone) <-chan error {
		t.Helper()
		full := startTransferFull(t, ctx, st, call, to, headers, dialtone)
		done := make(chan error, 1)
		go func() {
			defer close(done)
			if res := <-full; res.err != nil {
				done <- res.err
			}
		}()
		return done
	}

	directions := map[string]func(t *testing.T, st *serviceTest) *sipUADialogTest{
		"inbound": func(t *testing.T, st *serviceTest) *sipUADialogTest {
			call, _ := st.CreateInboundCall(t)
			return call
		},
		"outbound": func(t *testing.T, st *serviceTest) *sipUADialogTest {
			call, _, _ := st.CreateOutboundCall(t)
			return call
		},
	}

	captureSIPAudio := func(t *testing.T, media MediaPort) *audioCapture {
		t.Helper()
		port := getMediaPort(t, media)
		capture := &audioCapture{rate: port.audioOut.SampleRate()}
		old := port.audioOut.Swap(capture)
		t.Cleanup(func() { port.audioOut.Swap(old) })
		return capture
	}

	for direction, setupCall := range directions {
		t.Run(direction, func(t *testing.T) {
			t.Parallel()
			t.Run("normal", func(t *testing.T) {
				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*3)
				defer cancel()

				transferRes := startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")
				err = sendNotify(t, ctx, call, []int{100, 180, 200})
				require.NoError(t, err, "Failed to send NOTIFY requests")
				err = handleBye(t, ctx, reqChan, call) // Expexting BYE after successful transfer
				require.NoError(t, err, "Failed to process BYE request")
				select {
				case err := <-transferRes:
					require.NoError(t, err, "error transferring call, unexpected transfer API response")
				case <-ctx.Done():
					require.NoError(t, ctx.Err(), "timeout waiting for BYE to arrive")
				}
			})

			t.Run("response", func(t *testing.T) {
				// The API reports the outcome in the response, not just through
				// the error return.
				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*3)
				defer cancel()

				transferRes := startTransferFull(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")
				err = sendNotify(t, ctx, call, []int{100, 180, 200})
				require.NoError(t, err, "Failed to send NOTIFY requests")
				err = handleBye(t, ctx, reqChan, call)
				require.NoError(t, err, "Failed to process BYE request")

				select {
				case res := <-transferRes:
					require.NoError(t, res.err)
					require.NotNil(t, res.resp)
					require.NotEmpty(t, res.resp.TransferId, "the response must identify the transfer")
					require.Equal(t, livekit.SIPTransferStatus_STS_TRANSFER_SUCCESSFUL, res.resp.Status)
					require.Equal(t, livekit.SIPTransferReason_STR_COMPLETED, res.resp.Reason)
					require.Nil(t, res.resp.SipStatus)
				case <-ctx.Done():
					require.NoError(t, ctx.Err(), "timeout waiting for the transfer result")
				}
			})

			t.Run("noraml_concurrent", func(t *testing.T) {
				// Same as normal, but with multiple concurrent transfers API requests.
				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*3)
				defer cancel()

				transferResults := []<-chan error{
					startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED),
					startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED),
					startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED),
				}

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")
				err = sendNotify(t, ctx, call, []int{100, 180, 200})
				require.NoError(t, err, "Failed to send NOTIFY requests")
				err = handleBye(t, ctx, reqChan, call) // Expexting BYE after successful transfer
				require.NoError(t, err, "Failed to process BYE request")
				for _, transferRes := range transferResults {
					select {
					case err := <-transferRes:
						require.NoError(t, err, "error transferring call, unexpected transfer API response")
					case <-ctx.Done():
						require.NoError(t, ctx.Err(), "timeout waiting for BYE to arrive")
					}
				}
			})

			t.Run("with headers", func(t *testing.T) {
				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*3)
				defer cancel()

				headers := map[string]string{
					"X-Custom-Header": "custom-value",
				}
				transferRes := startTransfer(t, ctx, st, call, referTo, headers, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, headers))
				require.NoError(t, err, "Failed to process REFER request")
				err = sendNotify(t, ctx, call, []int{100, 180, 200})
				require.NoError(t, err, "Failed to send NOTIFY requests")
				err = handleBye(t, ctx, reqChan, call) // Expexting BYE after successful transfer
				require.NoError(t, err, "Failed to process BYE request")
				select {
				case err := <-transferRes:
					require.NoError(t, err, "error transferring call, unexpected transfer API response")
				case <-ctx.Done():
					require.NoError(t, ctx.Err(), "timeout waiting for BYE to arrive")
				}
			})

			t.Run("failed", func(t *testing.T) {
				// Transfer fails, we don't receive a BYE
				const finalNotifyStatus = 480

				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*3)
				defer cancel()

				transferRes := startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")
				err = sendNotify(t, ctx, call, []int{100, 180, finalNotifyStatus})
				require.NoError(t, err, "Failed to send NOTIFY requests")
				select {
				case <-time.After(time.Millisecond * 250):
					t.Logf("No BYE received, as expected")
				case msg := <-reqChan:
					t.Fatalf("Received unexpected request: %+v", msg)
				}
				err = sendBye(t, call)
				require.NoError(t, err, "Failed to send BYE request")
				select {
				case err := <-transferRes:
					t.Logf("Received error: %v", err)
					require.Error(t, err)
					var psErr psrpc.Error
					require.ErrorAs(t, err, &psErr)
					var sipErr *livekit.SIPStatus
					require.ErrorAs(t, err, &sipErr)
					require.Equal(t, livekit.SIPStatusCode(finalNotifyStatus), sipErr.Code)
					require.Equal(t, sipStatus(finalNotifyStatus), sipErr.Status)
				case <-ctx.Done():
					require.NoError(t, ctx.Err(), "timeout waiting for BYE to arrive")
				}
			})

			t.Run("failed_concurrent", func(t *testing.T) {
				// Transfer fails, we don't receive a BYE
				const finalNotifyStatus = 480

				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*3)
				defer cancel()

				transferResults := []<-chan error{
					startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED),
					startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED),
					startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED),
				}

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")
				err = sendNotify(t, ctx, call, []int{100, 180, finalNotifyStatus})
				require.NoError(t, err, "Failed to send NOTIFY requests")
				select {
				case <-time.After(time.Millisecond * 250):
					t.Logf("No BYE received, as expected")
				case msg := <-reqChan:
					t.Fatalf("Received unexpected request: %+v", msg)
				}
				err = sendBye(t, call)
				require.NoError(t, err, "Failed to send BYE request")
				for i, transferRes := range transferResults {
					select {
					case err := <-transferRes:
						t.Logf("Received error: %v for transfer %d", err, i)
						require.Error(t, err)
						var psErr psrpc.Error
						require.ErrorAs(t, err, &psErr)
						var sipErr *livekit.SIPStatus
						require.ErrorAs(t, err, &sipErr)
						require.Equal(t, livekit.SIPStatusCode(finalNotifyStatus), sipErr.Code)
						require.Equal(t, sipStatus(finalNotifyStatus), sipErr.Status)
					case <-ctx.Done():
						require.NoError(t, ctx.Err(), "timeout waiting for BYE to arrive")
					}
				}
			})

			t.Run("dialtone", func(t *testing.T) {
				// While a dial-tone transfer is pending the SIP participant hears
				// the requested regional ring tone instead of the room. A failed
				// transfer puts the room audio back.
				const finalNotifyStatus = 480

				t.Parallel()
				call := setupCall(t, st)
				room, media := lookupCall(t, st, call)
				roomOut := getRoomAudioOut(t, room)
				sipOut := captureSIPAudio(t, media)
				require.Same(t, media.GetOutboundAudioWriter(), roomOut.Get(), "room audio should reach the SIP leg before the transfer")

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*3)
				defer cancel()

				transferRes := startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_US)

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")
				require.Eventually(t, func() bool { return roomOut.Get() == nil },
					time.Second, 10*time.Millisecond, "room audio should be muted while the dial tone plays")
				require.Eventually(t, func() bool { return sipOut.toneSamples() > 0 },
					time.Second, 10*time.Millisecond, "dial tone should reach the SIP leg")

				err = sendNotify(t, ctx, call, []int{100, 180, finalNotifyStatus})
				require.NoError(t, err, "Failed to send NOTIFY requests")
				select {
				case err := <-transferRes:
					require.Error(t, err, "transfer should report the failure")
				case <-ctx.Done():
					require.NoError(t, ctx.Err(), "timeout waiting for the transfer to fail")
				}
				require.Same(t, media.GetOutboundAudioWriter(), roomOut.Get(), "room audio should be restored after a failed transfer")

				err = sendBye(t, call)
				require.NoError(t, err, "Failed to send BYE request")
			})

			t.Run("dialtone_room_detached", func(t *testing.T) {
				// Regression test to ensure that a nil outbound audio writer of
				// a room doesn't cause a panic cause a panic when a transfer happens.
				// The request only sets the deprecated play_dialtone, as older api servers do.
				t.Parallel()
				call := setupCall(t, st)
				room, media := lookupCall(t, st, call)
				sipOut := captureSIPAudio(t, media)
				require.NotNil(t, room.WriteOutboundAudioTo(nil), "room audio should have been attached before detaching it")

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*3)
				defer cancel()

				transferRes := make(chan error, 1)
				go func() {
					defer close(transferRes)
					deadline, _ := ctx.Deadline()
					_, err := st.Service.TransferSIPParticipant(ctx, &rpc.InternalTransferSIPParticipantRequest{
						SipCallId:      string(call.remoteTag),
						TransferTo:     referTo,
						PlayDialtone:   true,
						RingingTimeout: durationpb.New(time.Until(deadline) + (5 * time.Millisecond)),
					})
					if err != nil {
						transferRes <- err
					}
				}()

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")
				require.Eventually(t, func() bool { return sipOut.toneSamples() > 0 },
					time.Second, 10*time.Millisecond, "dial tone should reach the SIP leg even with no room audio attached")

				err = sendNotify(t, ctx, call, []int{100, 180, 200})
				require.NoError(t, err, "Failed to send NOTIFY requests")
				err = handleBye(t, ctx, reqChan, call) // Expecting BYE after successful transfer
				require.NoError(t, err, "Failed to process BYE request")
				select {
				case err := <-transferRes:
					require.NoError(t, err, "error transferring call, unexpected transfer API response")
				case <-ctx.Done():
					require.NoError(t, ctx.Err(), "timeout waiting for BYE to arrive")
				}
			})

			t.Run("refer_rejected", func(t *testing.T) {
				// The peer refuses the REFER outright, so no subscription is
				// created and the SIP status is reported as-is.
				const referStatus = 403

				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*3)
				defer cancel()

				transferRes := startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)

				err := handleRefer(t, ctx, reqChan, call, referStatus, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")

				select {
				case err := <-transferRes:
					t.Logf("Received error: %v", err)
					require.Error(t, err)
					var sipErr *livekit.SIPStatus
					require.ErrorAs(t, err, &sipErr)
					require.Equal(t, livekit.SIPStatusCode(referStatus), sipErr.Code)
				case <-ctx.Done():
					require.NoError(t, ctx.Err(), "timeout waiting for the transfer to fail")
				}
				err = sendBye(t, call)
				require.NoError(t, err, "Failed to send BYE request")
			})

			t.Run("no_notify", func(t *testing.T) {
				// REFER accepted, but the peer never reports an outcome, so the
				// transfer runs out of time.
				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()

				transferRes := startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")

				select {
				case err := <-transferRes:
					t.Logf("Received error: %v", err)
					require.Error(t, err)
					var psErr psrpc.Error
					require.ErrorAs(t, err, &psErr)
					require.Equal(t, psrpc.Canceled, psErr.Code())
				case <-time.After(3 * time.Second):
					require.Fail(t, "timeout waiting for the transfer to fail")
				}
				err = sendBye(t, call)
				require.NoError(t, err, "Failed to send BYE request")
			})

			t.Run("bye", func(t *testing.T) {
				// After REFER gets 202 we wait on NOTIFY; remote hangs up with BYE
				// instead, so the transfer outcome is never reported.
				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*5)
				defer cancel()

				headers := map[string]string{
					"X-Custom-Header": "custom-value",
				}
				transferRes := startTransferFull(t, ctx, st, call, referTo, headers, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, headers))
				require.NoError(t, err, "Failed to process REFER request")
				err = sendBye(t, call)
				require.NoError(t, err, "Failed to send BYE request")

				select {
				case res := <-transferRes:
					require.Error(t, res.err)
					require.Nil(t, res.resp)
					code, ok := psrpc.GetErrorCode(res.err)
					require.True(t, ok)
					require.Equal(t, psrpc.Aborted, code)
					transferErr := livekit.SIPTransferErrorFrom(res.err)
					require.NotNil(t, transferErr)
					require.Equal(t, livekit.SIPTransferReason_STR_CALL_ENDED, transferErr.Reason)
					require.Nil(t, transferErr.SipStatus, "no SIP status was reported for this transfer")
					require.NotEmpty(t, transferErr.TransferId)
				case <-ctx.Done():
					require.NoError(t, ctx.Err(), "timeout waiting for the transfer result")
				}
			})

			t.Run("bye_after_success", func(t *testing.T) {
				// Our peer reports the transfer succeeded, then BYEs the original
				// leg because it is no longer needed. The NOTIFY and the BYE are
				// handled on separate goroutines, so the result must still win
				// over the call ending.
				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*5)
				defer cancel()

				transferRes := startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")

				// Both requests are built before either is sent: the NOTIFY is
				// still in flight when the BYE goes out.
				notifyReq := call.NewRequest(sip.NOTIFY)
				notifyReq.AppendHeader(sip.NewHeader("Event", "refer"))
				notifyReq.AppendHeader(sip.NewHeader("Content-Type", "message/sipfrag"))
				notifyReq.SetBody([]byte(sip.NewResponse(200, sipStatus(200)).String()))
				byeReq := call.NewRequest(sip.BYE)

				// Send the NOTIFY without waiting for its response: it is only
				// answered once the result is handed over, and the call is being
				// torn down at the same time, so whether it gets answered at all
				// is not what this test is about.
				notifyTx, err := st.TestUA.Client.TransactionRequest(notifyReq)
				require.NoError(t, err)
				defer notifyTx.Terminate()

				resp := call.TransactionRequest(t, byeReq)
				require.Equal(t, sip.StatusCode(200), resp.StatusCode, "Expecting BYE-200 OK")

				select {
				case err := <-transferRes:
					require.NoError(t, err, "a completed transfer must not be reported as aborted")
				case <-ctx.Done():
					require.NoError(t, ctx.Err(), "timeout waiting for the transfer result")
				}
			})

			t.Run("terminated_subscription", func(t *testing.T) {
				// The peer ends the refer subscription while still reporting a
				// provisional status, so no final status will ever arrive.
				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*3)
				defer cancel()

				transferRes := startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")
				err = sendNotify(t, ctx, call, []int{100, 180})
				require.NoError(t, err, "Failed to send NOTIFY requests")

				start := time.Now()
				err = sendNotifyRaw(t, ctx, call, withSipfrag(100), withSubState("terminated;reason=noresource"))
				require.NoError(t, err, "Failed to send terminating NOTIFY request")

				select {
				case err := <-transferRes:
					t.Logf("Received error: %v", err)
					require.ErrorIs(t, err, errReferSubscriptionTerminated)
					var psErr psrpc.Error
					require.ErrorAs(t, err, &psErr)
					require.Equal(t, psrpc.UpstreamServerError, psErr.Code())
					// The point of the fix: fail now, not after the transfer deadline.
					require.Less(t, time.Since(start), 500*time.Millisecond)
				case <-ctx.Done():
					require.NoError(t, ctx.Err(), "timeout waiting for the transfer to fail")
				}
				err = sendBye(t, call)
				require.NoError(t, err, "Failed to send BYE request")
			})

			t.Run("terminated_subscription_no_body", func(t *testing.T) {
				// The peer ends the refer subscription with a NOTIFY that carries
				// no sipfrag at all, so there is no status to read and the
				// subscription state alone decides the outcome.
				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*3)
				defer cancel()

				transferRes := startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")
				err = sendNotify(t, ctx, call, []int{100})
				require.NoError(t, err, "Failed to send NOTIFY requests")
				err = sendNotifyRaw(t, ctx, call, withSubState("terminated;reason=giveup"))
				require.NoError(t, err, "Failed to send terminating NOTIFY request")

				select {
				case err := <-transferRes:
					t.Logf("Received error: %v", err)
					require.ErrorIs(t, err, errReferSubscriptionTerminated)
				case <-ctx.Done():
					require.NoError(t, ctx.Err(), "timeout waiting for the transfer to fail")
				}
				err = sendBye(t, call)
				require.NoError(t, err, "Failed to send BYE request")
			})

			t.Run("terminated_subscription_success", func(t *testing.T) {
				// The final NOTIFY of a successful transfer also terminates the
				// subscription, so success has to be decided first.
				t.Parallel()
				call := setupCall(t, st)

				reqChan := call.RegisterRequestChannel("")
				defer call.UnregisterRequestChannel("")

				ctx, cancel := context.WithTimeout(t.Context(), time.Second*3)
				defer cancel()

				transferRes := startTransfer(t, ctx, st, call, referTo, nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)

				err := handleRefer(t, ctx, reqChan, call, 202, expectHeaders(referTo, nil))
				require.NoError(t, err, "Failed to process REFER request")
				err = sendNotify(t, ctx, call, []int{100, 180})
				require.NoError(t, err, "Failed to send NOTIFY requests")
				err = sendNotifyRaw(t, ctx, call, withSipfrag(200), withSubState("terminated;reason=noresource"))
				require.NoError(t, err, "Failed to send final NOTIFY request")
				err = handleBye(t, ctx, reqChan, call) // Expecting BYE after successful transfer
				require.NoError(t, err, "Failed to process BYE request")
				select {
				case err := <-transferRes:
					require.NoError(t, err, "error transferring call, unexpected transfer API response")
				case <-ctx.Done():
					require.NoError(t, ctx.Err(), "timeout waiting for BYE to arrive")
				}
			})
		})
	}
}

func TestRouteSet(t *testing.T) {
	t.Parallel()
	st := NewServiceTest(t, nil)
	// makeRouteSetHeaders creates two Record-Route headers simulating two proxies
	// in the signaling path. Returns the headers and the expected Route order for
	// both UAC and UAS sides.
	makeRouteSetHeaders := func(t *testing.T, st *serviceTest) (rrHeaders []sip.Header, expectUAS, expectUAC []string) {
		t.Helper()
		uri := st.TestUA.LocalURI()
		uri1 := *uri
		uri1.User = "proxy-user1"
		uri1.UriParams = sip.NewParams()
		uri1.UriParams.Add("lr", "")
		uri1.UriParams.Add("check", "first")
		uri2 := *uri
		uri2.User = "proxy-user2"
		uri2.UriParams = sip.NewParams()
		uri2.UriParams.Add("lr", "")
		uri2.UriParams.Add("check", "second")
		rr1 := &sip.RecordRouteHeader{Address: uri1}
		rr2 := &sip.RecordRouteHeader{Address: uri2}
		// Record-Route order as seen on the wire: rr1 (topmost), rr2
		rrHeaders = []sip.Header{rr1, rr2}
		// UAS route set: in order (RFC 3261 §12.1.1)
		expectUAS = []string{rr1.Value(), rr2.Value()}
		// UAC route set: reversed (RFC 3261 §12.1.2)
		expectUAC = []string{rr2.Value(), rr1.Value()}
		return
	}

	// assertRouteHeaders verifies that a request carries the expected Route headers.
	assertRouteHeaders := func(t *testing.T, req *sip.Request, expected []string) {
		t.Helper()
		routeHeaders := req.GetHeaders("Route")
		require.Equal(t, len(expected), len(routeHeaders), "wrong number of Route headers")
		for i, exp := range expected {
			require.Equal(t, exp, routeHeaders[i].Value(), "Route header %d mismatch", i)
		}
	}

	t.Run("inbound", func(t *testing.T) {
		t.Parallel()
		// Server is UAS for inbound calls. Route set should be in order.

		t.Run("BYE", func(t *testing.T) {
			t.Parallel()
			rrHeaders, expectUAS, _ := makeRouteSetHeaders(t, st)
			call, ic := st.CreateInboundCall(t, withTestHeaders(rrHeaders...))

			byeSink := st.TestUA.RegisterSink(call.localTag, "BYE")
			defer st.TestUA.UnregisterSink(call.localTag, "BYE")

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			// Close triggers server-side BYE. Run in goroutine since Close
			// blocks until the BYE transaction completes.
			closed := make(chan error, 1)
			go func() {
				defer close(closed)
				closed <- ic.Close()
			}()

			select {
			case msg := <-byeSink:
				require.NotNil(t, msg)
				require.Equal(t, sip.BYE, msg.req.Method)
				assertRouteHeaders(t, msg.req, expectUAS)
				_ = msg.tx.Respond(sip.NewResponseFromRequest(msg.req, 200, "OK", nil))
			case <-ctx.Done():
				require.Fail(t, "timeout waiting for BYE")
			}
			err := <-closed
			require.NoError(t, err)
		})

		t.Run("REFER", func(t *testing.T) {
			t.Parallel()
			rrHeaders, expectUAS, _ := makeRouteSetHeaders(t, st)
			call, ic := st.CreateInboundCall(t, withTestHeaders(rrHeaders...))
			t.Cleanup(func() { ic.Close() })

			referSink := st.TestUA.RegisterSink(call.localTag, "REFER")
			defer st.TestUA.UnregisterSink(call.localTag, "REFER")

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			transferRes := make(chan error, 1)
			go func() {
				defer close(transferRes)
				_, err := ic.transferCall(ctx, "tel:+15551234567", nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)
				transferRes <- err
			}()

			select {
			case msg := <-referSink:
				require.NotNil(t, msg)
				require.Equal(t, sip.REFER, msg.req.Method)
				assertRouteHeaders(t, msg.req, expectUAS)
				_ = msg.tx.Respond(sip.NewResponseFromRequest(msg.req, 202, "Accepted", nil))
			case err := <-transferRes:
				require.Fail(t, "unexpected transfer result", err)
			case <-ctx.Done():
				require.Fail(t, "timeout waiting for REFER")
			}

			req := call.NewRequest(sip.BYE)
			resp := st.TestUA.TransactionRequest(t, req, false)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "Expecting 200 OK")

			// The call ended before any NOTIFY reported the transfer outcome.
			err := <-transferRes
			require.ErrorIs(t, err, errTransferCallEnded)
		})
	})

	t.Run("outbound", func(t *testing.T) {
		t.Parallel()
		// Server is UAC for outbound calls. Route set should be reversed.

		t.Run("ACK", func(t *testing.T) {
			t.Parallel()
			rrHeaders, _, expectUAC := makeRouteSetHeaders(t, st)
			call, _, ackReq := st.CreateOutboundCall(t, withTestHeaders(rrHeaders...))
			assertRouteHeaders(t, ackReq, expectUAC)

			req := call.NewRequest(sip.BYE)
			resp := st.TestUA.TransactionRequest(t, req, false)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "Expecting 200 OK")
		})

		t.Run("BYE", func(t *testing.T) {
			t.Parallel()
			rrHeaders, _, expectUAC := makeRouteSetHeaders(t, st)
			call, oc, _ := st.CreateOutboundCall(t, withTestHeaders(rrHeaders...))

			byeSink := st.TestUA.RegisterSink(call.localTag, "BYE")
			defer st.TestUA.UnregisterSink(call.localTag, "BYE")

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			closed := make(chan error, 1)
			go func() {
				defer close(closed)
				closed <- oc.Close(ctx)
			}()

			select {
			case msg := <-byeSink:
				require.NotNil(t, msg)
				require.Equal(t, sip.BYE, msg.req.Method)
				assertRouteHeaders(t, msg.req, expectUAC)
				_ = msg.tx.Respond(sip.NewResponseFromRequest(msg.req, 200, "OK", nil))
			case <-ctx.Done():
				require.Fail(t, "timeout waiting for BYE")
			}
			err := <-closed
			require.NoError(t, err)
		})

		t.Run("REFER", func(t *testing.T) {
			t.Parallel()
			rrHeaders, _, expectUAC := makeRouteSetHeaders(t, st)
			call, oc, _ := st.CreateOutboundCall(t, withTestHeaders(rrHeaders...))

			referSink := st.TestUA.RegisterSink(call.localTag, "REFER")
			defer st.TestUA.UnregisterSink(call.localTag, "REFER")

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			transferRes := make(chan error, 1)
			go func() {
				defer close(transferRes)
				_, err := oc.transferCall(ctx, "tel:+15551234567", nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)
				transferRes <- err
			}()

			select {
			case msg := <-referSink:
				require.NotNil(t, msg)
				require.Equal(t, sip.REFER, msg.req.Method)
				assertRouteHeaders(t, msg.req, expectUAC)
				_ = msg.tx.Respond(sip.NewResponseFromRequest(msg.req, 202, "Accepted", nil))
			case err := <-transferRes:
				require.Fail(t, "unexpected transfer result", err)
			case <-ctx.Done():
				require.Fail(t, "timeout waiting for REFER")
			}

			req := call.NewRequest(sip.BYE)
			resp := st.TestUA.TransactionRequest(t, req, false)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "Expecting 200 OK")

			// The call ended before any NOTIFY reported the transfer outcome.
			err := <-transferRes
			require.ErrorIs(t, err, errTransferCallEnded)
		})
	})
}

func TestRetransmission(t *testing.T) {
	t.Parallel()
	st := NewServiceTest(t, nil)
	// Withhold ACK, expect server-side retransmission of 200
	t.Run("INVITE-200", func(t *testing.T) {
		t.Parallel()

		call := newTestCall(st.TestUA, false)
		req, localSDP, err := call.Invite(nil)
		require.NoError(t, err)
		call.SetLocalSDP(localSDP)

		tx, err := st.TestUA.Client.TransactionRequest(req)
		require.NoError(t, err)
		t.Cleanup(tx.Terminate)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		resp := getFinalResponseOrFail(t, ctx, tx)
		require.Equal(t, sip.StatusCode(200), resp.StatusCode, "Expecting 200 OK")
		remoteTag, ok := resp.To().Params.Get("tag")
		require.True(t, ok, "remote tag should be present")
		call.SetRemoteTag(LocalTag(remoteTag))
		call.SetRemoteSDP(resp.Body())
		call.SetRouteSet(resp, true)
		t.Cleanup(func() {
			bye := call.NewRequest(sip.BYE)
			st.TestUA.TransactionRequest(t, bye, true)
		})

		for range 2 {
			resp = getFinalResponseOrFail(t, ctx, tx)
			require.Equal(t, sip.StatusCode(200), resp.StatusCode, "Expecting 200 OK")
		}

		call.localCseq--
		ackReq := call.NewRequest(sip.ACK)
		err = st.TestUA.Client.WriteRequest(ackReq)
		require.NoError(t, err)
	})

	// Resend invite-200, expect client-side retransmission of ACK
	t.Run("ACK", func(t *testing.T) {
		t.Skip("TODO: Known gap at this time")
		t.Parallel()

		call := newTestCall(st.TestUA, true)
		req := call.CreateSipParticipantRequest()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		inviteCh := make(chan *sipUARequest, 1)
		st.mu.Lock()
		st.Pending[string(call.remoteTag)] = inviteCh
		st.mu.Unlock()
		defer func() {
			st.mu.Lock()
			delete(st.Pending, string(call.remoteTag))
			st.mu.Unlock()
		}()

		_, err := st.Manager.CreateSIPParticipant(ctx, req)
		require.NoError(t, err)

		var msg *sipUARequest
		select {
		case msg = <-inviteCh:
			t.Logf("invite received: %+v", msg)
		case <-ctx.Done():
			require.Fail(t, "timeout waiting for invite")
		}

		require.NotNil(t, msg, "unexpected nil message")

		require.Equal(t, string(call.remoteTag), msg.req.From().Params.GetOr("tag", ""), "remote tag should be the same")
		require.Equal(t, call.remoteUser, msg.req.From().Address.User, "remote user should be the same")
		require.Equal(t, call.localUser, msg.req.To().Address.User, "local user should be the same")

		offer, err := sdp.ParseOfferWith(defaultCodecs, msg.req.Body())
		require.NoError(t, err)
		sdpAnswer, _, err := offer.Answer(netip.MustParseAddr("4.3.2.1"), 0xB00, sdp.EncryptionNone)
		require.NoError(t, err)
		answerBytes, err := sdpAnswer.SDP.Marshal()
		require.NoError(t, err)
		resp := sip.NewResponseFromRequest(msg.req, sip.StatusOK, "OK", answerBytes)
		resp.To().Params.Add("tag", call.localTag)

		call.callID = msg.req.CallID().Value()
		call.remoteCseq = msg.req.CSeq().SeqNo
		call.SetRemoteSDP(msg.req.Body())
		call.SetLocalSDP(resp.Body())
		call.SetRouteSet(resp, false)
		reqSink := st.TestUA.RegisterSink(call.localTag, "")

		// Now we want to send 3x 200 responses
		for range 3 {
			err = msg.tx.Respond(resp)
			require.NoError(t, err)

			select {
			case ack := <-reqSink:
				require.Equal(t, sip.ACK, ack.req.Method)
				require.Equal(t, msg.req.CSeq().SeqNo, ack.req.CSeq().SeqNo)
				require.Equal(t, msg.req.CallID().Value(), ack.req.CallID().Value())
				require.Equal(t, call.localTag, ack.req.To().Params.GetOr("tag", ""))
			case <-ctx.Done():
				require.Fail(t, "timeout waiting for ACK retransmission")
			}
		}
		t.Cleanup(func() {
			bye := call.NewRequest(sip.BYE)
			st.TestUA.TransactionRequest(t, bye, false)
		})
	})
}

func TestCancel(t *testing.T) {
	st := NewServiceTest(t, nil)

	// sipgo's client keys a CANCEL as its INVITE and swallows the CANCEL's 200. Cancelling
	// tests drop their INVITE client tx and send the CANCEL statelessly, so both the 200
	// and the 487 arrive unmatched and are routed here by Call-ID.
	var sinkMu sync.Mutex
	sinks := make(map[string]chan *sip.Response)
	st.TestUA.UA.TransactionLayer().UnhandledResponseHandler(func(_ *slog.Logger, res *sip.Response) {
		sinkMu.Lock()
		ch := sinks[res.CallID().Value()]
		sinkMu.Unlock()
		if ch != nil {
			select {
			case ch <- res:
			default:
			}
		}
	})
	responses := func(callID string) <-chan *sip.Response {
		ch := make(chan *sip.Response, 16)
		sinkMu.Lock()
		sinks[callID] = ch
		sinkMu.Unlock()
		return ch
	}
	// expect skips anything else, such as 180 retransmissions.
	expect := func(t *testing.T, ch <-chan *sip.Response, code sip.StatusCode, method sip.RequestMethod) *sip.Response {
		t.Helper()
		timeout := time.After(5 * time.Millisecond)
		for {
			select {
			case res := <-ch:
				if res.StatusCode == code && res.CSeq().MethodName == method {
					return res
				}
			case <-timeout:
				require.FailNow(t, "timeout", "waiting for %d to %s", code, method)
			}
		}
	}

	t.Run("not-found", func(t *testing.T) {
		t.Parallel()
		t.Log("Expecting no answer whatsoever")

		call := newTestCall(st.TestUA, false)
		req := call.NewRequest(sip.CANCEL)
		tx, err := st.TestUA.Client.TransactionRequest(req)
		require.NoError(t, err)
		t.Cleanup(tx.Terminate)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
		defer cancel()
		expectNoResponseTimeout(t, ctx, tx)
	})

	t.Run("found-ringing", func(t *testing.T) {
		t.Parallel()
		t.Log("Expecting 200 for the CANCEL and 487 for the INVITE")

		call := newTestCall(st.TestUA, false)
		req, _, err := call.Invite(nil)
		require.NoError(t, err)
		req.AppendHeader(sip.NewHeader(testRingForeverHeader, "true"))
		sink := responses(call.callID)

		tx, err := st.TestUA.Client.TransactionRequest(req)
		require.NoError(t, err)
		t.Cleanup(func() { tx.Terminate() })

		cancelReq := sip.NewCancelRequest(req)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
		defer cancel()
		resp := getResponseOrFailTimeout(t, ctx, tx)
		require.Equal(t, sip.StatusCode(100), resp.StatusCode, "Expecting 100 Trying")
		t.Cleanup(func() {
			st.TestUA.Client.WriteRequest(cancelReq)
		})
		resp = getResponseOrFailTimeout(t, ctx, tx)
		require.Equal(t, sip.StatusCode(180), resp.StatusCode, "Expecting 180 Ringing")
		_, ok := resp.To().Params.Get("tag")
		require.True(t, ok, "remote tag should be present")
		require.NotNil(t, resp.Contact())

		t.Log("Call waiting on room, cancelling")

		tx.Terminate()
		require.NoError(t, st.TestUA.Client.WriteRequest(cancelReq))
		expect(t, sink, sip.StatusOK, sip.CANCEL)
		res := expect(t, sink, sip.StatusRequestTerminated, sip.INVITE)
		require.NoError(t, st.TestUA.Client.WriteRequest(sip.NewAckRequest(req, res, nil)))
	})

	t.Run("found-answered", func(t *testing.T) {
		t.Parallel()
		t.Log("Expecting 200 for the CANCEL")

		// The CANCEL must carry the INVITE's Via to match its transaction. The client adds
		// that Via to this same request when it sends it.
		var invite *sip.Request
		testCall, _ := st.CreateInboundCall(t, func(req *sip.Request, _ *sip.Response) { invite = req })
		sink := responses(testCall.callID)

		require.NoError(t, st.TestUA.Client.WriteRequest(sip.NewCancelRequest(invite)))
		expect(t, sink, sip.StatusOK, sip.CANCEL)
	})
}

// audioCapture is a msdk.PCM16Writer that counts the samples written to it,
// and how many of them are non-silent.
type audioCapture struct {
	rate       int
	numSamples atomic.Int64
	total      atomic.Int64
}

func (w *audioCapture) String() string { return "audioCapture" }

func (w *audioCapture) SampleRate() int { return w.rate }

func (w *audioCapture) WriteSample(sample msdk.PCM16Sample) error {
	var n int64
	for _, v := range sample {
		if v != 0 {
			n++
		}
	}
	w.numSamples.Add(n)
	w.total.Add(int64(len(sample)))
	return nil
}

func (w *audioCapture) Close() error { return nil }

// toneSamples reports how many non-silent samples have been written so far.
func (w *audioCapture) toneSamples() int64 { return w.numSamples.Load() }

// totalSamples reports how many samples have been written so far, silent or not.
func (w *audioCapture) totalSamples() int64 { return w.total.Load() }
