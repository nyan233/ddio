// Package ddio dispatches nonblocking TCP, UDP and Unix stream events to reactors.
// Callbacks for a connection are serial. Write and Close are safe to call
// from other goroutines, including after the read callback has returned.
package ddio
