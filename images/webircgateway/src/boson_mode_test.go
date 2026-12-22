package webircgateway

import (
	"strings"
	"testing"
)

// A MODE naming our nick on a channel the gateway's state doesn't hold
// (patch 0003): upstream's inverted nil check panicked and the line never
// reached the browser. It must come through, and the channel be tracked.
func TestModeOnAnUnknownChannelReachesTheClient(t *testing.T) {
	c := NewClient(NewGateway("gateway"))
	c.IrcState.Nick = "alice"
	line := ":ChanServ!ChanServ@services. MODE #new +o alice"
	var got string
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("MODE on an unknown channel panicked: %v", r)
			}
		}()
		got = c.ProcessLineFromUpstream(line)
	}()
	if !strings.Contains(got, "MODE #new +o alice") {
		t.Fatalf("line not passed on: %q", got)
	}
	ch := c.IrcState.GetChannel("#new")
	if ch == nil {
		t.Fatal("channel not tracked")
	}
	if _, ok := ch.Modes["o"]; !ok {
		t.Fatalf("our +o not recorded: %v", ch.Modes)
	}
}
