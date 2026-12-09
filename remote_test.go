package main

import "testing"

func TestLoopbackURL(t *testing.T) {
	cases := []struct{ sock, gw, want string }{
		{"ws://192.168.201.84:3000/resources/ab/netinput.pointer.sock", "ws://127.0.0.1:3000", "ws://127.0.0.1:3000/resources/ab/netinput.pointer.sock"},
		{"wss://192.168.201.84:3001/resources/ab/netinput.pointer.sock", "wss://127.0.0.1:3001", "wss://127.0.0.1:3001/resources/ab/netinput.pointer.sock"},
		{"ws://evil.example/resources/ab/netinput.pointer.sock", "ws://127.0.0.1:3000", "ws://127.0.0.1:3000/resources/ab/netinput.pointer.sock"},
	}
	for _, c := range cases {
		got, err := loopbackURL(c.sock, c.gw)
		if err != nil || got != c.want {
			t.Fatalf("loopbackURL(%q) = %q, %v; want %q", c.sock, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "/tmp/netinput.pointer.sock", "http://x/y", "ws://x"} {
		if _, err := loopbackURL(bad, "ws://127.0.0.1:3000"); err == nil {
			t.Fatalf("loopbackURL(%q) should fail", bad)
		}
	}
}

func TestRegistrationPayload(t *testing.T) {
	p := registrationPayload("", false)
	m := p["manifest"].(map[string]any)
	if _, ok := m["signatures"]; ok {
		t.Fatal("unsigned manifest must not carry signatures")
	}
	perms := map[string]int{}
	for _, x := range m["permissions"].([]string) {
		perms[x]++
	}
	for _, need := range []string{"CONTROL_INPUT_TV", "CONTROL_MOUSE_AND_KEYBOARD", "READ_LGE_TV_INPUT_EVENTS"} {
		if perms[need] != 1 {
			t.Fatalf("%s appears %d times", need, perms[need])
		}
	}
	if _, ok := p["client-key"]; ok {
		t.Fatal("no client-key before pairing")
	}
	if registrationPayload("k", true)["client-key"] != "k" {
		t.Fatal("stored client-key not sent")
	}
	if !remoteButtons["ENTER"] || remoteButtons["OK"] || remoteButtons["enter"] {
		t.Fatal("button allowlist")
	}
}
