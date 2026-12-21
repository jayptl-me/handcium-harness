package agent

import (
	"context"
	"testing"

	"github.com/jayptl-me/handcium-harness/turn"
)

type ownerProbe struct {
	turn.Driver
	closed bool
}

func (p *ownerProbe) CloseTab(context.Context, int) error {
	p.closed = true
	return nil
}

func TestTabOwnerSurvivesResumeNotForeignOrLegacyState(t *testing.T) {
	s, _ := stubServer(t)
	s.touchSession("session-a", "")
	s.stateUpdate("session-a", map[string]any{"tabId": 7}, nil)
	s.touchSession("session-b", "")
	a := entryOf(s.loadState(), "session-a")
	b := entryOf(s.loadState(), "session-b")
	resumed := NewServer(s.Out)
	resumed.StatePath = s.StatePath
	probe := &ownerProbe{}
	var observed string
	resumed.DriverForOwner = func(owner string) turn.Driver {
		observed = owner
		return probe
	}
	resumed.driverFor("session-a", a)
	first := observed
	resumed.driverFor("session-b", b)
	if first == "" || first == "session-a" || observed == "" || first == observed {
		t.Fatal("sessions must have distinct opaque owners")
	}
	resumed.driverFor("session-b", a)
	if observed == first {
		t.Fatal("a copied state row must not confer another session's owner")
	}
	s.stateUpdate("legacy", map[string]any{"tabId": 9}, nil)
	resumed.touchSession("legacy", "")
	if resumed.forgetSession("legacy")["closed"] == true || probe.closed {
		t.Fatal("a legacy tab must not acquire a new owner")
	}
	resumed.touchSession("session-a", "")
	if resumed.forgetSession("session-a")["closed"] != true || !probe.closed || observed != first {
		t.Fatal("a resumed session must close with its original owner")
	}
}
