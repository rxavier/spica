package presence

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestOpenPageIsListening(t *testing.T) {
	Reset()
	Heard("example")
	r := Report("example", 0)
	if !r.Listening || r.Reason != "listening (page open)" {
		t.Fatalf("got %+v", r)
	}
	if !Listening("example", 0) {
		t.Fatalf("expected listening")
	}
	if Reason("example", 0) != "listening (page open)" {
		t.Fatalf("wrong reason")
	}
}

func TestForeignMountConnectionIsExternal(t *testing.T) {
	Reset()
	if got := Reason("example", 2); got != "listening (external player)" {
		t.Fatalf("got %q", got)
	}
}

func TestNobodyIsIdle(t *testing.T) {
	Reset()
	r := Report("example", 0)
	if r.Listening || r.Reason != "idle (nobody listening)" {
		t.Fatalf("got %+v", r)
	}
}

func TestRelaySessionsAndSummary(t *testing.T) {
	Reset()
	browser := RelayOpen("example", "Mozilla/5.0 Chrome/120 Safari")
	player := RelayOpen("example", "VLC/3.0")
	if len(browser) != 32 || browser == player {
		t.Fatalf("bad tokens %q %q", browser, player)
	}
	sum := RelaySummary("example")
	if sum.All != 2 || sum.Reading != 2 || sum.Players != 1 {
		t.Fatalf("summary=%+v", sum)
	}
	// A player reading bytes counts as listening; close it and only browser remains,
	// which is not a player.
	RelayTick("example", player)
	RelayClose("example", player)
	sum = RelaySummary("example")
	if sum.All != 1 || sum.Reading != 1 || sum.Players != 0 {
		t.Fatalf("after close summary=%+v", sum)
	}
	if got := Reason("example", 1); got != "idle (client paused)" &&
		!strings.HasPrefix(got, "idle") && !strings.HasPrefix(got, "listening") {
		t.Fatalf("unexpected reason %q", got)
	}
	RelayClose("example", browser)
	if got := Reason("example", 0); got != "idle (nobody listening)" {
		t.Fatalf("got %q", got)
	}
}

func TestPausedClientIsIdle(t *testing.T) {
	st := NewState()
	token := st.RelayOpen("example", "VLC")
	st.mu.Lock()
	st.sessions["example"][token].last = nowSeconds() - StallS - 5
	st.mu.Unlock()
	sum := st.RelaySummary("example")
	if sum.All != 1 || sum.Reading != 0 || sum.Players != 0 {
		t.Fatalf("summary=%+v", sum)
	}
	if r := st.Report("example", 1); r.Listening || r.Reason != "idle (client paused)" {
		t.Fatalf("got %+v", r)
	}
}

func TestReportJSONShape(t *testing.T) {
	st := NewState()
	st.Heard("x")
	data, err := json.Marshal(st.Report("x", 0))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"listening":true,"reason":"listening (page open)"}` {
		t.Fatalf("json=%s", data)
	}
	data, _ = json.Marshal(NewState().RelaySummary("x"))
	if string(data) != `{"all":0,"reading":0,"players":0}` {
		t.Fatalf("json=%s", data)
	}
}

func TestActiveBrowserRelayCountsEvenWithoutHeartbeat(t *testing.T) {
	st := NewState()
	token := st.RelayOpen("example", "Mozilla/5.0 Chrome/120 Safari")
	if r := st.Report("example", 1); !r.Listening || r.Reason != "listening (player connected)" {
		t.Fatalf("active browser relay = %+v", r)
	}
	st.mu.Lock()
	st.sessions["example"][token].last = nowSeconds() - StallS - 5
	st.mu.Unlock()
	if r := st.Report("example", 1); r.Listening || r.Reason != "idle (client paused)" {
		t.Fatalf("stalled browser relay = %+v", r)
	}
}

func TestExplicitStopSuppressesLateHeartbeatUntilNewPlay(t *testing.T) {
	st := NewState()
	st.Heard("example")
	st.Stopped("example")
	st.Heard("example")
	if r := st.Report("example", 0); r.Listening {
		t.Fatalf("late heartbeat after stop counted as listening: %+v", r)
	}
	_ = st.RelayOpen("example", "VLC/3.0")
	if r := st.Report("example", 1); !r.Listening {
		t.Fatalf("new playback did not clear stop state: %+v", r)
	}
	st.Heard("example")
	if r := st.Report("example", 0); !r.Listening {
		t.Fatalf("new play heartbeat did not count: %+v", r)
	}
}
