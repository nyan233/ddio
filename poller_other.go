//go:build unix && !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package ddio

func nativePoller(EngineConfig) (poller, error) { return nil, ErrBackendUnavailable }
