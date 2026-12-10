package main

// Remote keys (arrows, OK, back, home, playback...).
//
// webOS only accepts remote keys from paired second-screen clients: LG's
// phone app and Home Assistant's LG webOS TV integration connect to the TV's
// SSAP gateway (wss://:3001 or ws://:3000), register (a one-time prompt on
// the TV), ask it for the pointer input socket and send
// "type:button\nname:UP\n\n" there. The luna method returns a private socket
// that only the gateway may use, so the bridge does what those clients do,
// over loopback, and keeps the client key in its state folder.
//
// Registration message and button list follow aiowebostv
// (github.com/home-assistant-libs/aiowebostv, Apache-2.0).

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

/* ------------------------------------------------------ websocket client */

type wsConn struct {
	c  net.Conn
	br *bufio.Reader
	wm sync.Mutex
}

func wsDial(raw string, timeout time.Duration) (*wsConn, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: timeout}
	var c net.Conn
	switch u.Scheme {
	case "ws":
		c, err = d.Dial("tcp", u.Host)
	case "wss":
		// The TV's own gateway on loopback, with LG's self-signed certificate.
		c, err = tls.DialWithDialer(&d, "tcp", u.Host,
			&tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12})
	default:
		return nil, fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if err != nil {
		return nil, err
	}
	_ = c.SetDeadline(time.Now().Add(timeout))
	k := make([]byte, 16)
	_, _ = rand.Read(k)
	key := base64.StdEncoding.EncodeToString(k)
	path := u.RequestURI()
	req := "GET " + path + " HTTP/1.1\r\nHost: " + u.Host + "\r\nUpgrade: websocket\r\n" +
		"Connection: Upgrade\r\nSec-WebSocket-Key: " + key + "\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(c, req); err != nil {
		c.Close()
		return nil, err
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		c.Close()
		return nil, err
	}
	resp.Body.Close()
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if resp.StatusCode != 101 || resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(h[:]) {
		c.Close()
		return nil, fmt.Errorf("websocket handshake refused: %s", resp.Status)
	}
	_ = c.SetDeadline(time.Time{})
	return &wsConn{c: c, br: br}, nil
}

func (w *wsConn) writeFrame(op byte, p []byte) error {
	w.wm.Lock()
	defer w.wm.Unlock()
	h := []byte{0x80 | op}
	switch n := len(p); {
	case n < 126:
		h = append(h, 0x80|byte(n))
	case n <= 0xffff:
		h = append(h, 0x80|126, byte(n>>8), byte(n))
	default:
		h = append(h, 0x80|127)
		h = binary.BigEndian.AppendUint64(h, uint64(n))
	}
	m := make([]byte, 4)
	_, _ = rand.Read(m)
	h = append(h, m...)
	b := make([]byte, len(p))
	for i := range p {
		b[i] = p[i] ^ m[i%4]
	}
	_ = w.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := w.c.Write(append(h, b...))
	return err
}

func (w *wsConn) writeText(s string) error { return w.writeFrame(0x1, []byte(s)) }

// read returns the next text message, answering pings along the way.
func (w *wsConn) read(deadline time.Time) ([]byte, error) {
	_ = w.c.SetReadDeadline(deadline)
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(w.br, h[:]); err != nil {
			return nil, err
		}
		fin, op := h[0]&0x80 != 0, h[0]&0x0f
		n := uint64(h[1] & 0x7f)
		switch n {
		case 126:
			var e [2]byte
			if _, err := io.ReadFull(w.br, e[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(e[:]))
		case 127:
			var e [8]byte
			if _, err := io.ReadFull(w.br, e[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(e[:])
		}
		if n > 4<<20 {
			return nil, errors.New("websocket message too large")
		}
		var mask [4]byte
		if h[1]&0x80 != 0 {
			if _, err := io.ReadFull(w.br, mask[:]); err != nil {
				return nil, err
			}
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(w.br, p); err != nil {
			return nil, err
		}
		if h[1]&0x80 != 0 {
			for i := range p {
				p[i] ^= mask[i%4]
			}
		}
		switch op {
		case 0x8:
			return nil, errors.New("connection closed by the TV")
		case 0x9:
			_ = w.writeFrame(0xA, p)
			continue
		case 0xA:
			continue
		}
		msg = append(msg, p...)
		if fin {
			return msg, nil
		}
	}
}

func (w *wsConn) Close() { _ = w.c.Close() }

/* --------------------------------------------------------- SSAP session */

// Buttons the TV's input socket understands (aiowebostv's list).
var remoteButtons = func() map[string]bool {
	m := map[string]bool{}
	for _, b := range strings.Fields(`LEFT RIGHT UP DOWN RED GREEN YELLOW BLUE
		CHANNELUP CHANNELDOWN VOLUMEUP VOLUMEDOWN PLAY PAUSE STOP REWIND FASTFORWARD
		ASTERISK BACK EXIT ENTER AMAZON NETFLIX 3D_MODE AD ASPECT_RATIO CC DASH GUIDE
		HOME INFO INPUT_HUB LIST LIVE_ZOOM MAGNIFIER_ZOOM MENU MUTE MYAPPS POWER
		PROGRAM QMENU RECENT RECORD SAP SCREEN_REMOTE TELETEXT TEXTOPTION
		0 1 2 3 4 5 6 7 8 9`) {
		m[b] = true
	}
	return m
}()

var (
	errRemoteDenied  = errors.New("the TV refused the remote-control connection; accept the prompt on the TV and try again")
	errRemoteTimeout = errors.New("nobody accepted the remote-control prompt on the TV in time; accept it and try again")
)

// promptTimeout is how long a key press waits for the one-time prompt.
// HASSBRIDGE_REMOTE_PROMPT_TIMEOUT (seconds) overrides it, for testing.
var promptTimeout = func() time.Duration {
	var n int
	if _, err := fmt.Sscan(os.Getenv("HASSBRIDGE_REMOTE_PROMPT_TIMEOUT"), &n); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return 90 * time.Second
}()

func ssapGateways() []string {
	if v := os.Getenv("HASSBRIDGE_SSAP"); v != "" {
		return strings.Split(v, ",")
	}
	return []string{"wss://127.0.0.1:3001", "ws://127.0.0.1:3000"}
}

func ssapKeyPath() string { return filepath.Join(stateDir, "remote-key.json") }

func loadSSAPKey() string {
	var k struct {
		ClientKey string `json:"client_key"`
	}
	if b, err := os.ReadFile(ssapKeyPath()); err == nil {
		_ = json.Unmarshal(b, &k)
	}
	return k.ClientKey
}

func remotePaired() bool { return loadSSAPKey() != "" }

type remoteSession struct {
	mu    sync.Mutex
	main  *wsConn
	input *wsConn
	seq   int
	cfg   Config
	// Once drain runs it is the only reader of main; replies to requests
	// made after the handshake are handed over through pending.
	draining bool
	pmu      sync.Mutex
	pending  map[string]chan map[string]any
}

var remote remoteSession

func (s *remoteSession) reset() {
	if s.main != nil {
		s.main.Close()
	}
	if s.input != nil {
		s.input.Close()
	}
	s.main, s.input = nil, nil
	s.draining = false
}

// errNoReply: the gateway went quiet (as opposed to nobody accepting the prompt).
var errNoReply = errors.New("the TV's remote-control service didn't answer")

// next reads main-connection messages until one matches.
func (s *remoteSession) next(match func(map[string]any) bool, deadline time.Time) (map[string]any, error) {
	for {
		b, err := s.main.read(deadline)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return nil, errNoReply
			}
			return nil, err
		}
		var m map[string]any
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		if match(m) {
			return m, nil
		}
	}
}

func byID(id string) func(map[string]any) bool {
	return func(m map[string]any) bool { return fmt.Sprint(m["id"]) == id }
}

// The TV answers hello without an id; registration replies normally carry
// register_0, but a bare "registered" is accepted too.
func isHello(m map[string]any) bool { return m["type"] == "hello" }

func isRegistration(m map[string]any) bool {
	return fmt.Sprint(m["id"]) == "register_0" || m["type"] == "registered"
}

func (s *remoteSession) request(uri string, payload map[string]any) (map[string]any, error) {
	s.seq++
	id := fmt.Sprintf("hb_%d", s.seq)
	b, _ := json.Marshal(map[string]any{"id": id, "type": "request", "uri": "ssap://" + uri, "payload": payload})
	var m map[string]any
	if s.draining {
		ch := make(chan map[string]any, 1)
		s.pmu.Lock()
		if s.pending == nil {
			s.pending = map[string]chan map[string]any{}
		}
		s.pending[id] = ch
		s.pmu.Unlock()
		defer func() {
			s.pmu.Lock()
			delete(s.pending, id)
			s.pmu.Unlock()
		}()
		if err := s.main.writeText(string(b)); err != nil {
			return nil, err
		}
		select {
		case m = <-ch:
		case <-time.After(10 * time.Second):
			return nil, errNoReply
		}
	} else {
		if err := s.main.writeText(string(b)); err != nil {
			return nil, err
		}
		var err error
		if m, err = s.next(byID(id), time.Now().Add(10*time.Second)); err != nil {
			return nil, err
		}
	}
	if m["type"] == "error" {
		return nil, fmt.Errorf("%s: %v", uri, m["error"])
	}
	p, _ := m["payload"].(map[string]any)
	return p, nil
}

func (s *remoteSession) register(signed bool) (map[string]any, error) {
	b, _ := json.Marshal(map[string]any{"id": "register_0", "type": "register", "payload": registrationPayload(loadSSAPKey(), signed)})
	if err := s.main.writeText(string(b)); err != nil {
		return nil, err
	}
	return s.next(isRegistration, time.Now().Add(10*time.Second))
}

func (s *remoteSession) connect() error {
	var errs []string
	for _, gw := range ssapGateways() {
		c, err := wsDial(gw, 5*time.Second)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", gw, err))
			continue
		}
		s.main = c
		if err := s.handshake(gw); err != nil {
			s.reset()
			if errors.Is(err, errRemoteDenied) || errors.Is(err, errRemoteTimeout) {
				return err
			}
			errs = append(errs, fmt.Sprintf("%s: %v", gw, err))
			continue
		}
		return nil
	}
	return fmt.Errorf("could not reach the TV's remote-control service (%s)", strings.Join(errs, "; "))
}

func (s *remoteSession) handshake(gw string) error {
	if err := s.main.writeText(`{"id":"hello","type":"hello","payload":{}}`); err != nil {
		return err
	}
	if _, err := s.next(isHello, time.Now().Add(10*time.Second)); err != nil {
		return fmt.Errorf("hello: %w", err)
	}
	// Newer firmware wants system info before registration.
	_, _ = s.request("system/getSystemInfo", map[string]any{})

	resp, err := s.register(true)
	if err == nil && resp["type"] == "error" {
		logf("remote: signed registration refused (%v), retrying unsigned", resp["error"])
		resp, err = s.register(false)
	}
	if err != nil {
		return fmt.Errorf("register: %w", err)
	}
	if p, _ := resp["payload"].(map[string]any); resp["type"] == "response" && p["pairingType"] == "PROMPT" {
		logf("remote: waiting for the connection prompt on the TV to be accepted")
		_ = toast(s.cfg, "Home Assistant wants to send remote keys. Accept the prompt on screen.")
		resp, err = s.next(isRegistration, time.Now().Add(promptTimeout))
		if errors.Is(err, errNoReply) {
			return errRemoteTimeout
		}
		if err != nil {
			return err
		}
	}
	if resp["type"] == "error" {
		return fmt.Errorf("%w (%v)", errRemoteDenied, resp["error"])
	}
	if resp["type"] != "registered" {
		return fmt.Errorf("unexpected registration reply: %v", resp["type"])
	}
	if p, _ := resp["payload"].(map[string]any); p != nil {
		if k, _ := p["client-key"].(string); k != "" && k != loadSSAPKey() {
			if err := writeJSON(ssapKeyPath(), map[string]string{"client_key": k}, 0o600); err != nil {
				logf("remote: could not save the client key: %v", err)
			} else {
				logf("remote: paired with the TV's remote-control service")
			}
		}
	}

	p, err := s.request("com.webos.service.networkinput/getPointerInputSocket", map[string]any{})
	if err != nil {
		return err
	}
	sp, _ := p["socketPath"].(string)
	in, err := loopbackURL(sp, gw)
	if err != nil {
		return err
	}
	if s.input, err = wsDial(in, 5*time.Second); err != nil {
		return fmt.Errorf("input socket: %w", err)
	}
	s.draining = true
	go s.drain(s.main, s.input)
	return nil
}

// loopbackURL keeps the input socket on the TV itself: the gateway names its
// LAN address, the bridge always connects to the gateway host it used.
func loopbackURL(socketPath, gateway string) (string, error) {
	u, err := url.Parse(socketPath)
	if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Path == "" {
		return "", fmt.Errorf("unexpected input socket %q", socketPath)
	}
	g, err := url.Parse(gateway)
	if err != nil {
		return "", err
	}
	port := u.Port()
	if port == "" {
		port = g.Port()
	}
	u.Host = net.JoinHostPort(g.Hostname(), port)
	return u.String(), nil
}

// drain keeps both connections read (pings answered) and drops the session
// when either closes, so the next key press reconnects.
func (s *remoteSession) drain(main, input *wsConn) {
	done := make(chan struct{}, 2)
	for _, c := range []*wsConn{main, input} {
		go func(c *wsConn) {
			for {
				b, err := c.read(time.Time{})
				if err != nil {
					done <- struct{}{}
					return
				}
				var m map[string]any
				if c != main || json.Unmarshal(b, &m) != nil {
					continue
				}
				s.pmu.Lock()
				ch := s.pending[fmt.Sprint(m["id"])]
				s.pmu.Unlock()
				if ch != nil {
					select {
					case ch <- m:
					default:
					}
				}
			}
		}(c)
	}
	<-done
	s.mu.Lock()
	if s.main == main {
		logf("remote: connection to the TV's remote-control service closed")
		s.reset()
	}
	s.mu.Unlock()
}

var mediaActions = map[string]bool{"play": true, "pause": true, "stop": true, "rewind": true, "fastForward": true}

// mediaControl sends play/pause/stop... to the app's media session through
// webOS's media controls (what LG's own apps and HA's LG integration use).
// Apps act on these even where they ignore the PLAY/PAUSE buttons.
func mediaControl(cfg Config, action string) error {
	remote.mu.Lock()
	defer remote.mu.Unlock()
	remote.cfg = cfg
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if remote.main == nil {
			if err = remote.connect(); err != nil {
				return err
			}
		}
		if _, err = remote.request("media.controls/"+action, map[string]any{}); err == nil {
			return nil
		}
		var ne net.Error
		if errors.Is(err, errNoReply) || errors.As(err, &ne) || errors.Is(err, io.EOF) || strings.Contains(err.Error(), "closed") {
			remote.reset() // stale connection: reconnect once
			continue
		}
		return err // the TV answered with an error
	}
	return err
}

// sendKeys presses each key in turn, pairing first if needed.
func sendKeys(cfg Config, keys []string, gap time.Duration) error {
	remote.mu.Lock()
	defer remote.mu.Unlock()
	remote.cfg = cfg
	for i, k := range keys {
		if i > 0 && gap > 0 {
			time.Sleep(gap)
		}
		var err error
		for attempt := 0; attempt < 2; attempt++ {
			if remote.input == nil {
				if err = remote.connect(); err != nil {
					return err
				}
			}
			if err = remote.input.writeText("type:button\nname:" + k + "\n\n"); err == nil {
				break
			}
			remote.reset() // stale connection (TV restarted the gateway): reconnect once
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func registrationPayload(clientKey string, signed bool) map[string]any {
	perms := []string{"LAUNCH", "LAUNCH_WEBAPP", "APP_TO_APP", "CLOSE", "TEST_OPEN", "TEST_PROTECTED",
		"CONTROL_AUDIO", "CONTROL_DISPLAY", "CONTROL_INPUT_JOYSTICK", "CONTROL_INPUT_MEDIA_RECORDING",
		"CONTROL_INPUT_MEDIA_PLAYBACK", "CONTROL_INPUT_TV", "CONTROL_POWER", "CONTROL_TV_SCREEN",
		"READ_APP_STATUS", "READ_CURRENT_CHANNEL", "READ_INPUT_DEVICE_LIST", "READ_NETWORK_STATE",
		"READ_RUNNING_APPS", "READ_TV_CHANNEL_LIST", "WRITE_NOTIFICATION_TOAST", "READ_POWER_STATE",
		"READ_COUNTRY_INFO", "CONTROL_INPUT_TEXT", "CONTROL_MOUSE_AND_KEYBOARD", "READ_INSTALLED_APPS",
		"READ_SETTINGS"}
	signedPerms := []string{"TEST_SECURE", "CONTROL_INPUT_TEXT", "CONTROL_MOUSE_AND_KEYBOARD",
		"READ_INSTALLED_APPS", "READ_LGE_SDX", "READ_NOTIFICATIONS", "SEARCH", "WRITE_SETTINGS",
		"WRITE_NOTIFICATION_ALERT", "CONTROL_POWER", "READ_CURRENT_CHANNEL", "READ_RUNNING_APPS",
		"READ_UPDATE_INFO", "UPDATE_FROM_REMOTE_APP", "READ_LGE_TV_INPUT_EVENTS", "READ_TV_CURRENT_TIME"}
	manifest := map[string]any{"appVersion": "1.1", "manifestVersion": 1}
	if signed {
		manifest["permissions"] = perms
		manifest["signatures"] = []map[string]any{{"signature": ssapSignature, "signatureVersion": 1}}
		manifest["signed"] = map[string]any{
			"appId":                "com.lge.test",
			"created":              "20140509",
			"localizedAppNames":    map[string]string{"": "LG Remote App", "ko-KR": "리모컨 앱", "zxx-XX": "ЛГ Rэмotэ AПП"},
			"localizedVendorNames": map[string]string{"": "LG Electronics"},
			"permissions":          signedPerms,
			"serial":               "2f930e2d2cfe083771f68e4fe7bb07",
			"vendorId":             "com.lge",
		}
	} else {
		seen := map[string]bool{}
		var all []string
		for _, p := range append(append([]string{}, perms...), signedPerms...) {
			if !seen[p] {
				seen[p] = true
				all = append(all, p)
			}
		}
		manifest["permissions"] = all
	}
	p := map[string]any{"forcePairing": false, "pairingType": "PROMPT", "manifest": manifest}
	if clientKey != "" {
		p["client-key"] = clientKey
	}
	return p
}

const ssapSignature = "eyJhbGdvcml0aG0iOiJSU0EtU0hBMjU2Iiwia2V5SWQiOiJ0ZXN0LXNpZ25pbm" +
	"ctY2VydCIsInNpZ25hdHVyZVZlcnNpb24iOjF9.hrVRgjCwXVvE2OOSpDZ58hR" +
	"+59aFNwYDyjQgKk3auukd7pcegmE2CzPCa0bJ0ZsRAcKkCTJrWo5iDzNhMBWRy" +
	"aMOv5zWSrthlf7G128qvIlpMT0YNY+n/FaOHE73uLrS/g7swl3/qH/BGFG2Hu4" +
	"RlL48eb3lLKqTt2xKHdCs6Cd4RMfJPYnzgvI4BNrFUKsjkcu+WD4OO2A27Pq1n" +
	"50cMchmcaXadJhGrOqH5YmHdOCj5NSHzJYrsW0HPlpuAx/ECMeIZYDh6RMqaFM" +
	"2DXzdKX9NmmyqzJ3o/0lkk/N97gfVRLW5hA29yeAwaCViZNCP8iC9aO0q9fQoj" +
	"oa7NQnAtw=="
