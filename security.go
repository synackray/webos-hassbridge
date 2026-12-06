package main

// TLS identity, paired-client store and the pairing protocol.
//
// Pairing (one time, per Home Assistant instance):
//
//  1. HA connects over TLS, records the TV certificate's SHA-256 fingerprint
//     (tv_fp) and presents its own freshly generated client certificate
//     (client_fp). Neither is trusted yet.
//  2. POST /pair/start -> the TV generates an 80-bit code, shows it on screen
//     (toast) and writes it to a root-only file for `hassbridge pair-code`.
//     It returns a pairing id and a nonce. The code is never transmitted.
//  3. The user types the code into HA. HA sends
//     client_mac = HMAC(K, "client" || transcript), where
//     K = HMAC-SHA256(code, "hassbridge pairing v1") and the transcript binds
//     both certificate fingerprints, both nonces, the pairing id and the name.
//  4. The TV recomputes the transcript from what it actually sees on the TLS
//     connection (its own cert, the client cert in the handshake). If the MAC
//     matches, it pins client_fp and answers server_mac = HMAC(K, "server" ||
//     transcript). HA checks it before pinning tv_fp.
//
// A man in the middle presents a different certificate to at least one side,
// so the fingerprints in the two transcripts differ and the MACs fail. With
// 80 bits of entropy the code can't be brute-forced offline from a captured
// exchange. Online guessing is capped at 3 tries per code, and a code expires
// after 3 minutes.
//
// After pairing every request is mutual TLS 1.3: HA trusts only the pinned TV
// certificate and the TV serves only pinned client certificates.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

/* ------------------------------------------------------- server identity */

func formatFP(fp string) string {
	var parts []string
	for i := 0; i+2 <= len(fp); i += 2 {
		parts = append(parts, strings.ToUpper(fp[i:i+2]))
	}
	return strings.Join(parts, ":")
}

func certFP(der []byte) string {
	s := sha256.Sum256(der)
	return hex.EncodeToString(s[:])
}

// loadOrCreateServerCert returns the TV's TLS identity, generating a
// self-signed ECDSA P-256 certificate on first use.
func loadOrCreateServerCert() (tls.Certificate, string, error) {
	certPath := filepath.Join(stateDir, "server.crt")
	keyPath := filepath.Join(stateDir, "server.key")
	if c, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil {
		return c, certFP(c.Certificate[0]), nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	host, _ := os.Hostname()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "hassbridge " + host, Organization: []string{"webOS Bridge"}},
		NotBefore:             time.Now().Add(-24 * time.Hour),
		NotAfter:              time.Now().AddDate(100, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true, // self-signed: acts as its own (pinned) trust anchor
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return tls.Certificate{}, "", err
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return tls.Certificate{}, "", err
	}
	c, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	logf("generated new TLS identity %s", formatFP(certFP(der)))
	return c, certFP(der), nil
}

/* --------------------------------------------------------- paired clients */

type Client struct {
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	PairedAt    string `json:"paired_at"`
}

var (
	clientsMu    sync.Mutex
	clientsCache map[string]Client
	clientsMtime time.Time
)

func clientsPath() string { return filepath.Join(stateDir, "clients.json") }

func loadClients() []Client {
	var cs []Client
	b, err := os.ReadFile(clientsPath())
	if err == nil {
		_ = json.Unmarshal(b, &cs)
	}
	return cs
}

// isPaired checks a client certificate fingerprint, reloading clients.json
// when it changes on disk (so `hassbridge unpair` takes effect immediately).
func isPaired(fp string) (Client, bool) {
	clientsMu.Lock()
	defer clientsMu.Unlock()
	st, err := os.Stat(clientsPath())
	if err != nil {
		clientsCache = nil
		return Client{}, false
	}
	if clientsCache == nil || !st.ModTime().Equal(clientsMtime) {
		clientsCache = map[string]Client{}
		for _, c := range loadClients() {
			clientsCache[c.Fingerprint] = c
		}
		clientsMtime = st.ModTime()
	}
	c, ok := clientsCache[fp]
	return c, ok
}

func addClient(c Client) error {
	clientsMu.Lock()
	defer clientsMu.Unlock()
	cs := loadClients()
	out := cs[:0]
	for _, e := range cs {
		// re-pairing under the same name replaces the old certificate
		if e.Fingerprint != c.Fingerprint && e.Name != c.Name {
			out = append(out, e)
		}
	}
	out = append(out, c)
	clientsCache = nil
	return writeJSON(clientsPath(), out, 0o600)
}

func unpair(sel string) (int, error) {
	clientsMu.Lock()
	defer clientsMu.Unlock()
	cs := loadClients()
	var keep []Client
	for _, c := range cs {
		match := sel == "--all" || c.Name == sel ||
			(len(sel) >= 8 && strings.HasPrefix(c.Fingerprint, strings.ToLower(strings.ReplaceAll(sel, ":", ""))))
		if !match {
			keep = append(keep, c)
		}
	}
	if keep == nil {
		keep = []Client{}
	}
	clientsCache = nil
	return len(cs) - len(keep), writeJSON(clientsPath(), keep, 0o600)
}

/* ---------------------------------------------------------------- pairing */

const (
	pairTTL         = 3 * time.Minute
	pairMaxAttempts = 3
	pairMinInterval = 15 * time.Second
	codeAlphabet    = "0123456789ABCDEFGHJKMNPQRSTVWXYZ" // Crockford base32
	codeLen         = 16                                 // 80 bits
)

type pairing struct {
	id       string
	code     string // normalised, no dashes
	tvNonce  string
	expires  time.Time
	attempts int
}

var (
	pairMu      sync.Mutex
	activePair  *pairing
	lastPairReq time.Time
	pairStarts  []time.Time // sliding window, caps on-screen code spam
)

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func newCode() string {
	b := make([]byte, codeLen)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	out := make([]byte, codeLen)
	for i := range b {
		out[i] = codeAlphabet[int(b[i])&31] // 256 is a multiple of 32: unbiased
	}
	return string(out)
}

func displayCode(c string) string {
	return c[0:4] + "-" + c[4:8] + "-" + c[8:12] + "-" + c[12:16]
}

// normalizeCode accepts what a human types: lower case, dashes, spaces, O/I/L.
func normalizeCode(s string) string {
	s = strings.ToUpper(s)
	r := strings.NewReplacer("-", "", " ", "", "O", "0", "I", "1", "L", "1")
	return r.Replace(s)
}

func pairKey(code string) []byte {
	m := hmac.New(sha256.New, []byte(code))
	m.Write([]byte("hassbridge pairing v1"))
	return m.Sum(nil)
}

func pairTranscript(id, tvFP, clientFP, tvNonce, clientNonce, name string) []byte {
	return []byte(strings.Join([]string{"hassbridge-pair-v1", id, tvFP, clientFP, tvNonce, clientNonce, name}, "\n"))
}

func pairMAC(key []byte, role string, transcript []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(role + "\n"))
	m.Write(transcript)
	return hex.EncodeToString(m.Sum(nil))
}

var errPairRate = errors.New("too many pairing requests; wait and try again")

func startPairing() (*pairing, error) {
	pairMu.Lock()
	defer pairMu.Unlock()
	now := time.Now()
	// While a code is still live, don't replace it on every request.
	if activePair != nil && now.Before(activePair.expires) && now.Sub(lastPairReq) < pairMinInterval {
		return nil, errPairRate
	}
	recent := pairStarts[:0]
	for _, t := range pairStarts {
		if now.Sub(t) < 10*time.Minute {
			recent = append(recent, t)
		}
	}
	pairStarts = recent
	if len(pairStarts) >= 10 {
		return nil, errPairRate
	}
	pairStarts = append(pairStarts, now)
	lastPairReq = now
	p := &pairing{
		id:      randHex(12),
		code:    newCode(),
		tvNonce: randHex(16),
		expires: time.Now().Add(pairTTL),
	}
	activePair = p
	_ = os.MkdirAll(runDir, 0o700)
	_ = os.WriteFile(filepath.Join(runDir, "pairing-code"), []byte(displayCode(p.code)+"\n"), 0o600)
	go func(id string) {
		time.Sleep(pairTTL)
		clearPairing(id)
	}(p.id)
	return p, nil
}

func clearPairing(id string) {
	pairMu.Lock()
	defer pairMu.Unlock()
	if activePair != nil && (id == "" || activePair.id == id) {
		activePair = nil
		_ = os.Remove(filepath.Join(runDir, "pairing-code"))
	}
}

type pairFinishResult struct {
	ServerMAC string `json:"server_mac"`
}

var (
	errNoPairing  = errors.New("no pairing in progress or it expired; start again")
	errBadCode    = errors.New("pairing code did not match")
	errTooMany    = errors.New("too many wrong codes; start pairing again")
	errNoClientCe = errors.New("client certificate required for pairing")
)

func finishPairing(id, name, clientNonce, clientMAC, tvFP string, clientCert *x509.Certificate) (pairFinishResult, error) {
	pairMu.Lock()
	defer pairMu.Unlock()
	p := activePair
	if p == nil || p.id != id || time.Now().After(p.expires) {
		return pairFinishResult{}, errNoPairing
	}
	if clientCert == nil {
		return pairFinishResult{}, errNoClientCe
	}
	clientFP := certFP(clientCert.Raw)
	transcript := pairTranscript(p.id, tvFP, clientFP, p.tvNonce, clientNonce, name)
	key := pairKey(p.code)
	want := pairMAC(key, "client", transcript)
	if !hmac.Equal([]byte(want), []byte(strings.ToLower(clientMAC))) {
		p.attempts++
		if p.attempts >= pairMaxAttempts {
			activePair = nil
			_ = os.Remove(filepath.Join(runDir, "pairing-code"))
			return pairFinishResult{}, errTooMany
		}
		return pairFinishResult{}, errBadCode
	}
	if err := addClient(Client{Name: name, Fingerprint: clientFP, PairedAt: time.Now().UTC().Format(time.RFC3339)}); err != nil {
		return pairFinishResult{}, fmt.Errorf("saving client: %w", err)
	}
	activePair = nil
	_ = os.Remove(filepath.Join(runDir, "pairing-code"))
	logf("paired client %q (%s)", name, formatFP(clientFP)[:23])
	return pairFinishResult{ServerMAC: pairMAC(key, "server", transcript)}, nil
}
