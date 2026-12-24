package sip

import (
	"os"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	// The test UA sends no RTP, so every answered call would wait the full delay.
	audioBridgeMaxDelay = 10 * time.Millisecond
	os.Exit(m.Run())
}
