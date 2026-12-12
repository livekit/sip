package sip

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/stats"
)

type captureServerTx struct {
	resp *sip.Response
}

func (t *captureServerTx) Respond(res *sip.Response) error {
	t.resp = res
	return nil
}
func (t *captureServerTx) Terminate()            {}
func (t *captureServerTx) Done() <-chan struct{} { return nil }
func (t *captureServerTx) Err() error            { return nil }
func (t *captureServerTx) Acks() <-chan *sip.Request {
	return nil
}
func (t *captureServerTx) Cancels() <-chan *sip.Request {
	return nil
}

func newOPTIONSRequest() *sip.Request {
	return sip.NewRequest(sip.OPTIONS, sip.Uri{Host: "sip.test", Port: 5060})
}

func TestOnOptionsHealth(t *testing.T) {
	// MaxCpuUtilization=1.0 disables the under-load path so the test is stable on busy hosts.
	cfg := &config.Config{MaxCpuUtilization: 1.0, NodeID: "test-options"}
	mon, err := stats.NewMonitor(cfg)
	require.NoError(t, err)
	require.NoError(t, mon.Start(cfg))
	t.Cleanup(mon.Stop)

	cm := &callManager{mon: mon, byLocalTag: make(map[LocalTag]*inboundCall)}
	log := slog.Default()

	t.Run("healthy returns 200", func(t *testing.T) {
		require.Equal(t, stats.HealthOK, mon.Health())
		tx := &captureServerTx{}
		cm.HandleOptions(log, newOPTIONSRequest(), tx)
		require.NotNil(t, tx.resp)
		require.Equal(t, sip.StatusCode(200), tx.resp.StatusCode)
	})

	t.Run("shutdown returns 503 for out-of-dialog", func(t *testing.T) {
		mon.Shutdown()
		require.Equal(t, stats.HealthStopped, mon.Health())
		tx := &captureServerTx{}
		cm.HandleOptions(log, newOPTIONSRequest(), tx)
		require.NotNil(t, tx.resp)
		require.Equal(t, sip.StatusCode(503), tx.resp.StatusCode)
	})

	t.Run("shutdown returns 200 for in-dialog keepalive", func(t *testing.T) {
		require.Equal(t, stats.HealthStopped, mon.Health())
		const tag = "active-call-tag"
		cm.byLocalTag[LocalTag(tag)] = &inboundCall{}

		req := newOPTIONSRequest()
		to := &sip.ToHeader{
			Address: sip.Uri{User: "agent", Host: "sip.test", Port: 5060},
			Params:  sip.NewParams(),
		}
		to.Params.Add("tag", tag)
		req.AppendHeader(to)

		tx := &captureServerTx{}
		cm.HandleOptions(log, req, tx)
		require.NotNil(t, tx.resp)
		require.Equal(t, sip.StatusCode(200), tx.resp.StatusCode)
	})
}

func TestOnOptionsNotStarted(t *testing.T) {
	mon, err := stats.NewMonitor(&config.Config{MaxCpuUtilization: 0.9, NodeID: "test-ns"})
	require.NoError(t, err)
	// Intentionally do not Start — HealthNotStarted.
	require.Equal(t, stats.HealthNotStarted, mon.Health())

	cm := &callManager{mon: mon, byLocalTag: make(map[LocalTag]*inboundCall)}
	tx := &captureServerTx{}
	cm.HandleOptions(slog.Default(), newOPTIONSRequest(), tx)
	require.NotNil(t, tx.resp)
	require.Equal(t, sip.StatusCode(503), tx.resp.StatusCode)
}

// During drain, a stale in-dialog re-INVITE falls through the CSeq checks and
// lands on the readiness gate. Its 503 must not populate the provider-retry
// rejection cache: the replay is keyed by Call-ID + From-tag (shared by every
// re-INVITE in the dialog) and runs before dialog handling, so a cached entry
// would also block the dialog's next valid re-INVITE (#764).
func TestDrainStaleReinviteDoesNotBlockValidReinvite(t *testing.T) {
	st, _ := newServiceTestWithProcessor(t)
	call, _, _ := st.CreateOutboundCall(t)

	// A far-end re-INVITE with a fresh CSeq is accepted and recorded.
	req, _, err := call.Invite(nil)
	require.NoError(t, err)
	resp := call.TransactionRequest(t, req)
	require.Equal(t, sip.StatusCode(200), resp.StatusCode, "first re-INVITE should be accepted")

	// The node starts draining.
	st.Manager.mon.Shutdown()
	require.Equal(t, stats.HealthStopped, st.Manager.mon.Health())

	// A stale re-INVITE (retransmitted CSeq) arrives as its own transaction and
	// gets the readiness 503.
	call.localCseq--
	staleReq, _, err := call.Invite(nil)
	require.NoError(t, err)
	staleResp := call.TransactionRequest(t, staleReq)
	require.Equal(t, sip.StatusServiceUnavailable, staleResp.StatusCode,
		"stale re-INVITE during drain should get the readiness 503")

	// The dialog is not poisoned: the next valid re-INVITE still succeeds
	// instead of being replayed the cached 503.
	validReq, _, err := call.Invite(nil)
	require.NoError(t, err)
	validResp := call.TransactionRequest(t, validReq)
	require.Equal(t, sip.StatusCode(200), validResp.StatusCode,
		"valid re-INVITE after the drain rejection must reach the active call")
}
