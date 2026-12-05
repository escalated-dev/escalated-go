package plugins

import (
	"errors"
	"io"
	"log"
	"testing"
)

// After Close the runtime is not started again, whatever asks for it.
func TestAClosedBridgeDoesNotStartTheRuntime(t *testing.T) {
	b := newBridge(RuntimeConfig{Enabled: true, Command: "escalated-no-such-node-binary"}, "test", log.New(io.Discard, "", 0), nil)
	b.close()
	b.close() // twice is fine

	if _, err := b.ensure(); !errors.Is(err, ErrRuntimeUnavailable) {
		t.Fatalf("ensure after close: %v, want ErrRuntimeUnavailable", err)
	}
	if b.failures != 0 {
		t.Fatalf("ensure tried to start the runtime after close (%d failures)", b.failures)
	}
}
