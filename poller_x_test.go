package ddio

import (
	"errors"
	"testing"
)

func TestBackendSelection(t *testing.T) {
	cfg := EngineConfig{Backend: "invalid", Reactors: 1, Handler: Handler{OnRead: func(Conn) {}}}
	if _, err := NewEngine(cfg); !errors.Is(err, ErrBackendUnavailable) {
		t.Fatal(err)
	}
	cfg.Backend = Poll
	e, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if e.Backend() != Poll {
		t.Fatal(e.Backend())
	}
	if err = e.Close(); err != nil {
		t.Fatal(err)
	}
}
