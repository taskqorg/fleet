package main

import "testing"

// A slow dispatch pass must see a newer verified poll without reviving a host that stopped polling.
func TestDispatchHostLivenessDuringPass(t *testing.T) {
	a := &App{}
	now := nowMs()
	snapshot := float64(now - onlineMs)
	k := &dispatchContext{persistedSeen: map[string]float64{"polling": snapshot, "offline": snapshot}}
	for _, id := range []string{"polling", "offline"} {
		if !k.hostOnline(a, id, now-onlineMs) {
			t.Fatalf("%s was offline at the start of the pass", id)
		}
	}

	// These are the cache updates made around an authenticated host poll.
	a.enterHostPoll("polling")
	a.exitHostPoll("polling")
	now = nowMs()
	if k.hostOnline(a, "offline", now) {
		t.Fatal("host without a newer poll is online after its heartbeat expired")
	}
	if !k.hostOnline(a, "polling", now) {
		t.Fatal("host with a newer poll is offline in the same dispatch pass")
	}

	a.enterHostPoll("first-poll")
	defer a.exitHostPoll("first-poll")
	if k.hostOnline(a, "first-poll", nowMs()) {
		t.Fatal("first poll made a host eligible without its observation in the pass")
	}
}
