package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

type server struct {
	cfg  Config
	tvFP string
}

func writeJSONResp(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func errResp(w http.ResponseWriter, status int, msg string) {
	writeJSONResp(w, status, map[string]string{"error": msg})
}

func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	b, err := io.ReadAll(r.Body)
	if err != nil {
		errResp(w, http.StatusRequestEntityTooLarge, "body too large")
		return false
	}
	if len(b) == 0 {
		b = []byte("{}")
	}
	if err := json.Unmarshal(b, v); err != nil {
		errResp(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

func peerCert(r *http.Request) *x509.Certificate {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return nil
	}
	return r.TLS.PeerCertificates[0]
}

func (s *server) sourceAllowed(r *http.Request) bool {
	if len(s.cfg.AllowFrom) == 0 {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	for _, a := range s.cfg.AllowFrom {
		if _, n, err := net.ParseCIDR(a); err == nil && n.Contains(ip) {
			return true
		}
		if p := net.ParseIP(a); p != nil && p.Equal(ip) {
			return true
		}
	}
	return false
}

// paired wraps a handler so it only runs for pinned client certificates.
func (s *server) paired(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := peerCert(r)
		if c == nil {
			errResp(w, http.StatusUnauthorized, "client certificate required: pair this client first")
			return
		}
		if _, ok := isPaired(certFP(c.Raw)); !ok {
			errResp(w, http.StatusUnauthorized, "client is not paired")
			return
		}
		h(w, r)
	}
}

func method(m string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != m {
			errResp(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h(w, r)
	}
}

var nameRe = regexp.MustCompile(`^[\w .:@()\-]{1,64}$`)

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()

	// --- unauthenticated: health + pairing --------------------------------
	mux.HandleFunc("/health", method("GET", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, 200, map[string]any{"ok": true, "version": version})
	}))

	mux.HandleFunc("/pair/start", method("POST", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			ClientName string `json:"client_name"`
		}
		if !readBody(w, r, &b) {
			return
		}
		if !nameRe.MatchString(b.ClientName) {
			errResp(w, 400, "client_name must be 1-64 plain characters")
			return
		}
		p, err := startPairing()
		if err != nil {
			errResp(w, http.StatusTooManyRequests, err.Error())
			return
		}
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		logf("pairing requested by %q from %s", b.ClientName, host)
		shown := toast(s.cfg, fmt.Sprintf("Home Assistant pairing code: %s (from %s, valid 3 minutes)", displayCode(p.code), host)) == nil
		writeJSONResp(w, 200, map[string]any{
			"pairing_id": p.id,
			"tv_nonce":   p.tvNonce,
			"expires_in": int(pairTTL.Seconds()),
			"displayed":  shown,
		})
	}))

	mux.HandleFunc("/pair/finish", method("POST", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			PairingID   string `json:"pairing_id"`
			ClientName  string `json:"client_name"`
			ClientNonce string `json:"client_nonce"`
			ClientMAC   string `json:"client_mac"`
		}
		if !readBody(w, r, &b) {
			return
		}
		if !nameRe.MatchString(b.ClientName) || len(b.ClientNonce) < 32 || len(b.ClientMAC) != 64 {
			errResp(w, 400, "malformed pairing request")
			return
		}
		res, err := finishPairing(b.PairingID, b.ClientName, b.ClientNonce, b.ClientMAC, s.tvFP, peerCert(r))
		switch {
		case err == nil:
			_ = toast(s.cfg, "Home Assistant paired: "+b.ClientName)
			writeJSONResp(w, 200, res)
		case errors.Is(err, errBadCode):
			errResp(w, http.StatusForbidden, err.Error())
		case errors.Is(err, errTooMany), errors.Is(err, errNoPairing):
			errResp(w, http.StatusGone, err.Error())
		default:
			errResp(w, http.StatusBadRequest, err.Error())
		}
	}))

	// --- paired clients only ----------------------------------------------
	mux.HandleFunc("/info", method("GET", s.paired(func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, 200, getInfo(s.cfg))
	})))

	mux.HandleFunc("/state", method("GET", s.paired(func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, 200, getState(s.cfg))
	})))

	mux.HandleFunc("/events", method("GET", s.paired(s.events)))

	mux.HandleFunc("/screenshot", method("GET", s.paired(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		wd, _ := strconv.Atoi(q.Get("width"))
		ht, _ := strconv.Atoi(q.Get("height"))
		img, err := captureScreen(s.cfg, q.Get("method"), wd, ht)
		if err != nil {
			errResp(w, http.StatusBadGateway, err.Error())
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(img)
	})))

	mux.HandleFunc("/toast", method("POST", s.paired(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Message string `json:"message"`
		}
		if !readBody(w, r, &b) {
			return
		}
		if b.Message == "" || !utf8.ValidString(b.Message) {
			errResp(w, 400, "message is required")
			return
		}
		if err := toast(s.cfg, b.Message); err != nil {
			errResp(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSONResp(w, 200, map[string]bool{"ok": true})
	})))

	mux.HandleFunc("/reboot", method("POST", s.paired(func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, http.StatusAccepted, map[string]bool{"ok": true})
		go func() { time.Sleep(500 * time.Millisecond); reboot() }()
	})))

	mux.HandleFunc("/keep-awake", method("POST", s.paired(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Enabled *bool `json:"enabled"`
		}
		if !readBody(w, r, &b) {
			return
		}
		if b.Enabled == nil {
			errResp(w, 400, "enabled must be true or false")
			return
		}
		v, err := writeKeepAwake(*b.Enabled)
		if err != nil {
			errResp(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSONResp(w, 200, map[string]any{"keep_awake": truthy(v), "raw": v})
	})))

	mux.HandleFunc("/apps", method("GET", s.paired(func(w http.ResponseWriter, r *http.Request) {
		apps, err := listApps()
		if err != nil {
			errResp(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSONResp(w, 200, map[string]any{"apps": apps})
	})))

	mux.HandleFunc("/power-on", method("POST", s.paired(func(w http.ResponseWriter, r *http.Request) {
		woke, err := powerOn()
		if err != nil {
			errResp(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSONResp(w, 200, map[string]any{"woke": woke, "state": currentPowerState()})
	})))

	mux.HandleFunc("/inputs", method("GET", s.paired(func(w http.ResponseWriter, r *http.Request) {
		inputs, err := listInputs()
		if err != nil {
			errResp(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSONResp(w, 200, map[string]any{"inputs": inputs})
	})))

	mux.HandleFunc("/power-off", method("POST", s.paired(func(w http.ResponseWriter, r *http.Request) {
		if err := powerOff(); err != nil {
			errResp(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSONResp(w, 200, map[string]bool{"ok": true})
	})))

	mux.HandleFunc("/volume", method("POST", s.paired(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Action string `json:"action"` // up | down | mute | set
			Mute   *bool  `json:"mute"`
			Level  *int   `json:"level"`
		}
		if !readBody(w, r, &b) {
			return
		}
		var err error
		switch b.Action {
		case "up", "down":
			err = volumeStep(b.Action == "up")
		case "mute":
			if b.Mute == nil {
				errResp(w, 400, "mute must be true or false")
				return
			}
			err = setMute(*b.Mute)
		case "set":
			if b.Level == nil || *b.Level < 0 || *b.Level > 100 {
				errResp(w, 400, "level must be 0-100")
				return
			}
			err = setVolume(*b.Level)
		default:
			errResp(w, 400, "action must be up, down, mute or set")
			return
		}
		if err != nil {
			errResp(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSONResp(w, 200, map[string]any{"ok": true, "audio": readAudio()})
	})))

	mux.HandleFunc("/homebrew", method("GET", s.paired(func(w http.ResponseWriter, r *http.Request) {
		checking := false
		if r.URL.Query().Get("check") == "1" {
			checking = requestCheck(s.cfg)
		}
		snap := homebrewSnapshot()
		snap["repos"] = homebrewRepos(s.cfg)
		if checking {
			snap["checking"] = true
		}
		writeJSONResp(w, 200, snap)
	})))

	mux.HandleFunc("/homebrew/update", method("POST", s.paired(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			ID    string `json:"id"`
			Force bool   `json:"force"`
		}
		if !readBody(w, r, &b) {
			return
		}
		st, err := startUpdate(b.ID, b.Force)
		switch {
		case errors.Is(err, errHBUnknown):
			errResp(w, 404, err.Error())
		case errors.Is(err, errHBNoUpdate), errors.Is(err, errHBInUse), errors.Is(err, errHBBusy):
			errResp(w, 409, err.Error())
		case err != nil:
			errResp(w, 500, err.Error())
		default:
			writeJSONResp(w, 202, map[string]any{"ok": true, "id": b.ID, "installing": st})
		}
	})))

	mux.HandleFunc("/media", method("POST", s.paired(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Action string `json:"action"`
		}
		if !readBody(w, r, &b) {
			return
		}
		if !mediaActions[b.Action] {
			errResp(w, 400, "action must be play, pause, stop, rewind or fastForward")
			return
		}
		if err := mediaControl(s.cfg, b.Action); err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, errRemoteDenied) || errors.Is(err, errRemoteTimeout) {
				status = http.StatusConflict
			}
			errResp(w, status, err.Error())
			return
		}
		writeJSONResp(w, 200, map[string]any{"ok": true})
	})))

	mux.HandleFunc("/key", method("POST", s.paired(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Keys    []string `json:"keys"`
			DelayMS int      `json:"delay_ms"`
		}
		if !readBody(w, r, &b) {
			return
		}
		if len(b.Keys) == 0 || len(b.Keys) > 50 {
			errResp(w, 400, "keys must list 1-50 buttons")
			return
		}
		if b.DelayMS < 0 || b.DelayMS > 5000 {
			errResp(w, 400, "delay_ms must be 0-5000")
			return
		}
		for i, k := range b.Keys {
			k = strings.ToUpper(strings.TrimSpace(k))
			if !remoteButtons[k] {
				errResp(w, 400, fmt.Sprintf("unknown button %q", b.Keys[i]))
				return
			}
			b.Keys[i] = k
		}
		if err := sendKeys(s.cfg, b.Keys, time.Duration(b.DelayMS)*time.Millisecond); err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, errRemoteDenied) || errors.Is(err, errRemoteTimeout) {
				status = http.StatusConflict
			}
			errResp(w, status, err.Error())
			return
		}
		writeJSONResp(w, 200, map[string]any{"ok": true, "sent": len(b.Keys)})
	})))

	appIDRe := regexp.MustCompile(`^[A-Za-z0-9][\w.\-]{0,127}$`)
	mux.HandleFunc("/launch", method("POST", s.paired(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			AppID   string         `json:"app_id"`
			Wake    *bool          `json:"wake"`
			Guard   bool           `json:"guard"`   // the client just woke the TV itself (Wake-on-LAN)
			Reclaim string         `json:"reclaim"` // home (default) | any | off
			Params  map[string]any `json:"params"`
		}
		if !readBody(w, r, &b) {
			return
		}
		if !appIDRe.MatchString(b.AppID) {
			errResp(w, 400, "app_id must be an app id like org.moonfin.webos")
			return
		}
		woke := false
		if b.Wake == nil || *b.Wake {
			var err error
			if woke, err = powerOn(); err != nil {
				errResp(w, http.StatusBadGateway, "waking the TV: "+err.Error())
				return
			}
		}
		switch b.Reclaim {
		case "", "home", "any", "off":
		default:
			errResp(w, 400, "reclaim must be home, any or off")
			return
		}
		launchedAt := time.Now()
		if err := launchApp(b.AppID, b.Params); err != nil {
			errResp(w, http.StatusBadGateway, err.Error())
			return
		}
		resp := map[string]any{"ok": true, "woke": woke, "state": currentPowerState()}
		if woke || b.Guard {
			o := guardFocus(b.AppID, b.Params, b.Reclaim, launchedAt, 6*time.Second, 2)
			resp["opened"], resp["relaunched"], resp["displaced_by"] = o.Opened, o.Relaunched, o.DisplacedBy
		}
		writeJSONResp(w, 200, resp)
	})))

	lunaURI := regexp.MustCompile(`^(luna|palm)://[\w.\-]+/.+`)
	mux.HandleFunc("/luna", method("POST", s.paired(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			URI     string         `json:"uri"`
			Payload map[string]any `json:"payload"`
			AppID   string         `json:"app_id"`
			Timeout int            `json:"timeout"`
		}
		if !readBody(w, r, &b) {
			return
		}
		if !lunaURI.MatchString(b.URI) {
			errResp(w, 400, "uri must look like luna://service.name/method")
			return
		}
		if !lunaAllowed(s.cfg, b.URI) {
			errResp(w, http.StatusForbidden, "uri is not in lunaAllow")
			return
		}
		t := b.Timeout
		if t < 1 || t > 120 {
			t = 15
		}
		logf("luna: %s", b.URI)
		res, err := luna(b.URI, b.Payload, lunaOpts{appID: b.AppID, timeout: time.Duration(t) * time.Second})
		if err != nil {
			errResp(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSONResp(w, 200, map[string]any{"response": res})
	})))

	mux.HandleFunc("/exec", method("POST", s.paired(func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg.AllowShell {
			errResp(w, http.StatusForbidden, `shell access is disabled (set "allowShell": true in config.json)`)
			return
		}
		var b struct {
			Command string `json:"command"`
			Timeout int    `json:"timeout"`
		}
		if !readBody(w, r, &b) {
			return
		}
		if b.Command == "" {
			errResp(w, 400, "command is required")
			return
		}
		t := b.Timeout
		if t < 1 || t > 300 {
			t = 30
		}
		logf("exec: %s", b.Command)
		writeJSONResp(w, 200, runShell(b.Command, time.Duration(t)*time.Second))
	})))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.sourceAllowed(r) {
			errResp(w, http.StatusForbidden, "source address not allowed")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		errResp(w, 500, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	ch := live.addListener()
	defer live.removeListener(ch)
	power, app := live.snapshot()
	first, _ := json.Marshal(map[string]any{"power": power, "app": app, "media": live.mediaSnapshot()})
	fmt.Fprintf(w, "retry: 5000\n\nevent: update\ndata: %s\n\n", first)
	fl.Flush()
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			if _, err := w.Write(msg); err != nil {
				return
			}
			fl.Flush()
		case <-tick.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

func serve(cfg Config) error {
	cert, fp, err := loadOrCreateServerCert()
	if err != nil {
		return fmt.Errorf("TLS identity: %w", err)
	}
	s := &server{cfg: cfg, tvFP: fp}
	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		// Ask for a client certificate but don't chain-verify it: clients are
		// self-signed and authorised by pinned fingerprint (see paired()).
		// TLS 1.3 still proves the client holds the matching private key.
		ClientAuth: tls.RequestClientCert,
	}
	addr := net.JoinHostPort(cfg.Bind, strconv.Itoa(cfg.Port))
	ln, err := tls.Listen("tcp", addr, tlsCfg)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
		ErrorLog:          nil,
	}
	startWatchers()
	if len(homebrewRepos(s.cfg)) > 0 {
		go homebrewLoop(s.cfg)
	}
	logf("using %s", lunaSend)
	logf("hassbridge %s listening on https://%s (TLS identity %s, %d paired client(s), shell %s)",
		version, addr, formatFP(fp)[:23]+"…", len(loadClients()), map[bool]string{true: "ENABLED", false: "disabled"}[cfg.AllowShell])

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-sig; _ = srv.Close() }()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

var _ = strings.TrimSpace
