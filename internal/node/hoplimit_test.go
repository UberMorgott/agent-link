package node

import "testing"

// MaxAutoDepth is the hop limit of the test nodes; a real project has none by
// default.
const MaxAutoDepth = 8

// Held reports whether m is past the test nodes' hop limit.
func (m Message) Held() bool { return m.asksAnyone() && m.AutoDepth > MaxAutoDepth }

// Without a limit set, agents may go on for any number of hops.
func TestNoHopLimitByDefault(t *testing.T) {
	n := &Node{auto: newAutonomy("")}
	m := Message{AskSeats: []string{"s"}, AutoDepth: 255}
	if n.overDepth(m) || n.AutoHeld(m) {
		t.Fatal("held without a limit")
	}
	n.auto.cfg.MaxDepth = MaxAutoDepth
	if !n.AutoHeld(m) {
		t.Fatal("a set limit does not hold")
	}
}
