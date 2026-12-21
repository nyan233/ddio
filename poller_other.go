//go:build unix && !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package ddio

const nativeBackend = Poll

func nativePoller() (poller, error) { return nil, ErrBackendUnavailable }
