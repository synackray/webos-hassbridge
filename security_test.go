package main

import (
	"testing"
	"time"
)

// Shared vector: the Home Assistant integration's tests assert the same values,
// so both implementations of the pairing proof are pinned to each other.
func TestPairMACVector(t *testing.T) {
	key := pairKey(normalizeCode("7k2q-m9xd-4htp-w3ra"))
	tr := pairTranscript("id123", repeat("aa", 32), repeat("bb", 32), repeat("cc", 16), repeat("dd", 16), "Home Assistant 1a2b3c4d")
	if got := pairMAC(key, "client", tr); got != "0fc3600f687c914ac97077f09be15df5e01531bd0680ad902f7ef803c4bb9e27" {
		t.Fatalf("client mac %s", got)
	}
	if got := pairMAC(key, "server", tr); got != "59adb94b0760588733e4fc13eeb0e3280c56fe3f9291d6613b5f6804b0cbe30d" {
		t.Fatalf("server mac %s", got)
	}
}

func repeat(s string, n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += s
	}
	return out
}

func TestNormalizeCode(t *testing.T) {
	if got := normalizeCode(" o1l2-iabc "); got != "01121ABC" {
		t.Fatal(got)
	}
}

func TestNewCode(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		c := newCode()
		if len(c) != codeLen || seen[c] {
			t.Fatalf("bad or repeated code %q", c)
		}
		for _, r := range c {
			if !containsRune(codeAlphabet, r) {
				t.Fatalf("code %q has %q outside the alphabet", c, r)
			}
		}
		seen[c] = true
	}
}

func containsRune(s string, r rune) bool {
	for _, x := range s {
		if x == r {
			return true
		}
	}
	return false
}

func TestLunaAllow(t *testing.T) {
	cfg := Config{LunaAllow: []string{"luna://com.webos.service.tvpower/*", "luna://com.example/exact"}}
	cases := map[string]bool{
		"luna://com.webos.service.tvpower/power/turnOffScreen": true,
		"luna://com.example/exact":                             true,
		"luna://com.example/exactly":                           false,
		"luna://com.webos.service.tvpowerX/x":                  false,
		"luna://com.webos.settingsservice/setSystemSettings":   false,
	}
	for uri, want := range cases {
		if lunaAllowed(cfg, uri) != want {
			t.Errorf("%s: want %v", uri, want)
		}
	}
	if lunaAllowed(Config{LunaAllow: []string{}}, "luna://a/b") {
		t.Error("empty allowlist must deny")
	}
}

func TestPairingLockout(t *testing.T) {
	stateDir, runDir = t.TempDir(), t.TempDir()
	activePair, pairStarts = nil, nil
	p, err := startPairing()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := startPairing(); err != errPairRate {
		t.Fatal("a live code must not be replaced immediately")
	}
	for i := 0; i < pairMaxAttempts-1; i++ {
		if _, err := finishPairing(p.id, "x", repeat("e", 32), repeat("0", 64), "fp", nil); err != errNoClientCe {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	activePair.expires = time.Now().Add(-time.Second)
	if _, err := finishPairing(p.id, "x", repeat("e", 32), repeat("0", 64), "fp", nil); err != errNoPairing {
		t.Fatal("expired pairing must be refused:", err)
	}
}
