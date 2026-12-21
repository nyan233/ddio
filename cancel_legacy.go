//go:build !go1.21

package ddio

import "context"

// Go 1.19 and 1.20 lack context.AfterFunc. Only cancellable pending
// operations need a watcher, which is released on completion.
func onCancel(ctx context.Context, f func()) func() bool {
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			f()
		case <-stop:
		}
	}()
	return func() bool { close(stop); return true }
}
