package integration

import (
	"fmt"
	"log"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// The platform all tests share, started once: tests only make calls on it.
// Outbound tests call from srvOut into srvIn, which takes the inbound calls of all tests.
var srvIn, srvOut *SIPServer

func runWithPlatform(m *testing.M) int {
	t := &mainTB{}
	defer t.cleanup()
	srvIn = runSIPServer(t, runLiveKit(t))
	srvOut = runSIPServer(t, runLiveKit(t))
	// Lets both services register their RPC handlers.
	time.Sleep(2 * time.Second)

	code := m.Run()
	t.failed = code != 0
	return code
}

var uniqLast atomic.Uint32

// uniqNumber is a phone number no other test uses on the shared platform.
func uniqNumber() string {
	return fmt.Sprintf("+1555%07d", uniqLast.Add(1))
}

// uniqName is a room name no other test uses on the shared platform.
func uniqName(name string) string {
	return fmt.Sprintf("%s-%d", name, uniqLast.Add(1))
}

// mainTB is the lktest.TB of the platform setup, which runs outside any test.
type mainTB struct {
	cleanups []func()
	failed   bool
}

func (t *mainTB) Failed() bool     { return t.failed }
func (t *mainTB) Cleanup(f func()) { t.cleanups = append(t.cleanups, f) }

func (t *mainTB) cleanup() {
	for i := len(t.cleanups) - 1; i >= 0; i-- {
		t.cleanups[i]()
	}
	t.cleanups = nil
}

func (t *mainTB) Log(args ...any)                 { log.Println(args...) }
func (t *mainTB) Logf(format string, args ...any) { log.Printf(format, args...) }

func (t *mainTB) Error(args ...any) {
	t.failed = true
	t.Log(args...)
}

func (t *mainTB) Errorf(format string, args ...any) {
	t.failed = true
	t.Logf(format, args...)
}

// FailNow removes the containers, unlike log.Fatal.
func (t *mainTB) FailNow() {
	t.failed = true
	t.cleanup()
	os.Exit(1)
}

func (t *mainTB) Fatal(args ...any) {
	t.Log(args...)
	t.FailNow()
}

func (t *mainTB) Fatalf(format string, args ...any) {
	t.Logf(format, args...)
	t.FailNow()
}

func (t *mainTB) Skip(args ...any)                 { t.Fatal(args...) }
func (t *mainTB) Skipf(format string, args ...any) { t.Fatalf(format, args...) }
