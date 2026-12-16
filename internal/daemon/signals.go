package daemon

import (
	"os"
	"os/signal"
	"syscall"
)

func watchSignals(done <-chan struct{}, on func()) {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(ch)
	select {
	case <-done:
		return
	case <-ch:
	}
	// Restore signal handling before the potentially blocking shutdown callback.
	signal.Stop(ch)
	on()
}
