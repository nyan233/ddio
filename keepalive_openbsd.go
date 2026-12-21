package ddio

// OpenBSD exposes no per-socket TCP keepalive period.
func setKeepAlivePeriod(int) {}
