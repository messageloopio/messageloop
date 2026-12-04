package messageloopgo

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// TestCloseRacesConnErrorNotify pins the P1-13 fix: handleError used to take
// the connectErrCh reference under c.mu and send after unlocking, racing
// Close()'s close under the same lock — a send on a closed channel panics
// and the surrounding select/default cannot prevent it. The send now happens
// inside the same critical section, so a concurrent Close is serialized.
// This test fails (panics) on the pre-fix code under load.
func TestCloseRacesConnErrorNotify(t *testing.T) {
	for round := 0; round < 50; round++ {
		ctx, cancel := context.WithCancel(context.Background())
		c := newClient(ctx, cancel, newFakeTransport(), defaultOptions())

		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := 0; i < 500; i++ {
				c.handleError(fmt.Errorf("conn error %d", i), true)
			}
		}()
		for i := 0; i < 20; i++ {
			_ = c.Close()
			time.Sleep(time.Microsecond)
		}
		<-done
		cancel()
	}
	_ = errors.New
}
