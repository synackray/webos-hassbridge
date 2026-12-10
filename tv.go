package main

// Everything that talks to webOS: luna-send, subscriptions, metrics, actions.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func logf(format string, args ...any) { log.Printf(format, args...) }

/* ------------------------------------------------------------- luna-send */

type lunaOpts struct {
	appID   string
	timeout time.Duration
	strict  bool // fail when returnValue == false
}

func firstJSON(out []byte) map[string]any {
	for _, line := range bytes.Split(out, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) > 0 && line[0] == '{' {
			var m map[string]any
			if json.Unmarshal(line, &m) == nil {
				return m
			}
		}
	}
	if i := bytes.IndexByte(out, '{'); i >= 0 { // pretty-printed (-f) output
		var m map[string]any
		if json.Unmarshal(out[i:], &m) == nil {
			return m
		}
	}
	return nil
}

func luna(uri string, payload any, o lunaOpts) (map[string]any, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	p, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if o.timeout == 0 {
		o.timeout = 15 * time.Second
	}
	args := []string{"-n", "1"}
	if o.appID != "" {
		args = append(args, "-a", o.appID)
	}
	args = append(args, uri, string(p))
	ctx, cancel := context.WithTimeout(context.Background(), o.timeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, lunaSend, args...)
	cmd.Stderr = &stderr
	out, runErr := cmd.Output()
	res := firstJSON(out)
	if res == nil {
		msg := "no JSON response from luna-send"
		if runErr != nil {
			msg = runErr.Error()
		}
		if s := strings.TrimSpace(stderr.String()); s != "" {
			msg += ": " + s
		}
		return nil, errors.New(msg)
	}
	if o.strict {
		if rv, ok := res["returnValue"].(bool); ok && !rv {
			et, _ := res["errorText"].(string)
			if et == "" {
				et = "luna call failed: " + uri
			}
			return res, errors.New(et)
		}
	}
	return res, nil
}

func lunaAny(uris []string, payload any, o lunaOpts) (map[string]any, error) {
	o.strict = true
	var last error
	for _, u := range uris {
		r, err := luna(u, payload, o)
		if err == nil {
			return r, nil
		}
		last = err
	}
	return nil, last
}

// subscribe keeps a `luna-send -i` subscription alive forever, restarting it
// when it exits (webOS restarts some services on standby) and rotating
// through fallback URIs while none has produced a good answer.
func subscribe(name string, uris []string, payload map[string]any, onMsg func(map[string]any)) {
	payload["subscribe"] = true
	p, _ := json.Marshal(payload)
	idx := 0
	backoff := time.Second
	for {
		uri := uris[idx%len(uris)]
		cmd := exec.Command(lunaSend, "-i", uri, string(p))
		stdout, err := cmd.StdoutPipe()
		good := false
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			logf("subscription %s: %v", name, err)
		} else {
			sc := bufio.NewScanner(stdout)
			sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
			for sc.Scan() {
				line := bytes.TrimSpace(sc.Bytes())
				if len(line) == 0 || line[0] != '{' {
					continue
				}
				var m map[string]any
				if json.Unmarshal(line, &m) != nil {
					continue
				}
				if rv, ok := m["returnValue"].(bool); ok && !rv {
					logf("subscription %s: error from %s: %v", name, uri, m["errorText"])
					_ = cmd.Process.Kill()
					break
				}
				if !good {
					good = true
					backoff = time.Second
					logf("subscribed %s via %s", name, uri)
				}
				onMsg(m)
			}
			_ = cmd.Wait()
		}
		if !good {
			idx++
		}
		time.Sleep(backoff)
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

/* ------------------------------------------------------------ live state */

type PowerState struct {
	State      *string `json:"state"`
	Processing *string `json:"processing"`
	Reason     *string `json:"reason"`
}

type AppState struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// MediaState is what webOS's media service says about the app in front:
// state is "playing", "paused" or whatever webOS reports; nil when no media.
type MediaState struct {
	AppID string `json:"app_id"`
	State string `json:"state"`
}

type liveState struct {
	mu        sync.Mutex
	power     *PowerState
	app       *AppState
	media     *MediaState
	appSeenAt map[string]time.Time // when each app last came to the front
	titles    map[string]string
	titlesAt  time.Time
	listeners map[chan []byte]struct{}
}

var live = &liveState{titles: map[string]string{}, listeners: map[chan []byte]struct{}{}, appSeenAt: map[string]time.Time{}}

func strPtr(m map[string]any, keys ...string) *string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return &v
		}
	}
	return nil
}

func eq(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (l *liveState) snapshot() (*PowerState, *AppState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.power, l.app
}

func (l *liveState) mediaSnapshot() *MediaState {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.media
}

// setMedia takes com.webos.media/getForegroundAppInfo: the entry for the
// app in front if there is one, else the first media entry.
func (l *liveState) setMedia(m map[string]any) {
	list, ok := m["foregroundAppInfo"].([]any)
	if !ok {
		return // not a state message (e.g. the subscription's first ack)
	}
	_, app := l.snapshot()
	var pick *MediaState
	for _, e := range list {
		em, _ := e.(map[string]any)
		id, _ := em["appId"].(string)
		st, _ := em["playState"].(string)
		if id == "" {
			continue
		}
		ms := &MediaState{AppID: id, State: st}
		if pick == nil || (app != nil && app.ID == id) {
			pick = ms
		}
	}
	l.mu.Lock()
	changed := (l.media == nil) != (pick == nil) || (pick != nil && *l.media != *pick)
	if changed {
		l.media = pick
	}
	l.mu.Unlock()
	if changed {
		if pick != nil {
			logf("media: %s %s", pick.AppID, pick.State)
		}
		l.broadcast(map[string]any{"media": pick})
	}
}

func (l *liveState) broadcast(v any) {
	b, _ := json.Marshal(v)
	msg := []byte("event: update\ndata: " + string(b) + "\n\n")
	l.mu.Lock()
	defer l.mu.Unlock()
	for ch := range l.listeners {
		select {
		case ch <- msg:
		default: // slow client: drop; it re-syncs via /state polling
		}
	}
}

func (l *liveState) addListener() chan []byte {
	ch := make(chan []byte, 16)
	l.mu.Lock()
	l.listeners[ch] = struct{}{}
	l.mu.Unlock()
	return ch
}

func (l *liveState) removeListener(ch chan []byte) {
	l.mu.Lock()
	delete(l.listeners, ch)
	l.mu.Unlock()
}

func (l *liveState) setPower(m map[string]any) {
	p := &PowerState{State: strPtr(m, "state"), Processing: strPtr(m, "processing"), Reason: strPtr(m, "reason", "powerOnReason")}
	l.mu.Lock()
	changed := l.power == nil || !eq(l.power.State, p.State) || !eq(l.power.Processing, p.Processing)
	stateChanged := l.power == nil || !eq(l.power.State, p.State)
	if changed {
		l.power = p
	}
	l.mu.Unlock()
	if stateChanged && p.State != nil {
		logf("power state: %s", *p.State)
	}
	if changed {
		l.broadcast(map[string]any{"power": p})
	}
}

func (l *liveState) refreshTitles(force bool) {
	l.mu.Lock()
	if !force && time.Since(l.titlesAt) < time.Minute {
		l.mu.Unlock()
		return
	}
	l.titlesAt = time.Now()
	l.mu.Unlock()
	res, err := lunaAny([]string{
		"luna://com.webos.applicationManager/listApps",
		"luna://com.webos.service.applicationmanager/listApps",
	}, nil, lunaOpts{})
	if err != nil {
		logf("listApps failed: %v", err)
		return
	}
	titles := map[string]string{}
	if apps, ok := res["apps"].([]any); ok {
		for _, a := range apps {
			if am, ok := a.(map[string]any); ok {
				id, _ := am["id"].(string)
				title, _ := am["title"].(string)
				if id != "" {
					if title == "" {
						title = id
					}
					titles[id] = title
				}
			}
		}
	}
	l.mu.Lock()
	l.titles = titles
	l.mu.Unlock()
}

func (l *liveState) setApp(m map[string]any) {
	id, _ := m["appId"].(string)
	l.mu.Lock()
	_, known := l.titles[id]
	l.mu.Unlock()
	if id != "" && !known {
		l.refreshTitles(false)
	}
	l.mu.Lock()
	title := ""
	if id != "" {
		title = l.titles[id]
		if title == "" {
			title = id
		}
	}
	a := &AppState{ID: id, Title: title}
	changed := l.app == nil || *l.app != *a
	if changed {
		l.app = a
		if id != "" {
			l.appSeenAt[id] = time.Now()
		}
	}
	l.mu.Unlock()
	if changed {
		l.broadcast(map[string]any{"app": a})
	}
}

func startWatchers() {
	live.refreshTitles(true)
	go subscribe("power", []string{"luna://com.webos.service.tvpower/power/getPowerState"},
		map[string]any{}, live.setPower)
	go subscribe("foreground-app", []string{
		"luna://com.webos.applicationManager/getForegroundAppInfo",
		"luna://com.webos.service.applicationmanager/getForegroundAppInfo",
	}, map[string]any{}, live.setApp)
	go subscribe("media", []string{"luna://com.webos.media/getForegroundAppInfo"},
		map[string]any{}, live.setMedia)
	go func() {
		for range time.Tick(30 * time.Minute) {
			live.refreshTitles(true)
		}
	}()
}

/* ---------------------------------------------------------------- metrics */

func readText(p string) (string, bool) {
	b, err := os.ReadFile(sysfsRoot + p)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// LG keeps the SoC temperature in its own /proc files on TVs that have no
// standard thermal zones (e.g. the 2023 G3): plain integers in °C.
var lgTemperatureFiles = []string{
	"/proc/thermalinfo/soc_temperature",
	"/proc/lg/pm/temperature",
}

func parseTemperature(raw string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return 0, false
	}
	if v > 1000 || v < -1000 { // millidegrees
		v /= 1000
	}
	if v <= -40 || v >= 150 { // implausible
		return 0, false
	}
	return float64(int(v*10+0.5)) / 10, true
}

func readTemperature() *float64 {
	// Standard Linux thermal zones: report the hottest.
	zones, _ := filepath.Glob(sysfsRoot + "/sys/class/thermal/thermal_zone*/temp")
	var max *float64
	for _, z := range zones {
		b, err := os.ReadFile(z)
		if err != nil {
			continue
		}
		if v, ok := parseTemperature(string(b)); ok && (max == nil || v > *max) {
			vv := v
			max = &vv
		}
	}
	if max != nil {
		return max
	}
	// LG-specific fallbacks, first readable one wins.
	for _, f := range lgTemperatureFiles {
		if raw, ok := readText(f); ok {
			if v, ok := parseTemperature(raw); ok {
				return &v
			}
		}
	}
	return nil
}

type Memory struct {
	TotalKB     int64   `json:"total_kb"`
	AvailableKB int64   `json:"available_kb"`
	UsedPct     float64 `json:"used_pct"`
}

func readMemory() *Memory {
	raw, ok := readText("/proc/meminfo")
	if !ok {
		return nil
	}
	m := map[string]int64{}
	for _, l := range strings.Split(raw, "\n") {
		k, v, found := strings.Cut(l, ":")
		if !found {
			continue
		}
		f := strings.Fields(v)
		if len(f) > 0 {
			n, _ := strconv.ParseInt(f[0], 10, 64)
			m[strings.TrimSpace(k)] = n
		}
	}
	total := m["MemTotal"]
	if total == 0 {
		return nil
	}
	avail, ok := m["MemAvailable"]
	if !ok {
		avail = m["MemFree"] + m["Cached"]
	}
	used := float64(int((1-float64(avail)/float64(total))*1000+0.5)) / 10
	return &Memory{TotalKB: total, AvailableKB: avail, UsedPct: used}
}

func readLoad() []float64 {
	raw, ok := readText("/proc/loadavg")
	if !ok {
		return nil
	}
	f := strings.Fields(raw)
	if len(f) < 3 {
		return nil
	}
	out := make([]float64, 3)
	for i := 0; i < 3; i++ {
		out[i], _ = strconv.ParseFloat(f[i], 64)
	}
	return out
}

func readBootTime() *int64 {
	if raw, ok := readText("/proc/stat"); ok {
		for _, l := range strings.Split(raw, "\n") {
			if strings.HasPrefix(l, "btime ") {
				n, err := strconv.ParseInt(strings.TrimSpace(l[6:]), 10, 64)
				if err == nil {
					return &n
				}
			}
		}
	}
	return nil
}

type Storage struct {
	Path    string `json:"path"`
	TotalKB int64  `json:"total_kb"`
	FreeKB  int64  `json:"free_kb"`
}

func readStorage(p string) *Storage {
	var st syscall.Statfs_t
	if err := syscall.Statfs(p, &st); err != nil {
		return nil
	}
	bs := int64(st.Bsize)
	return &Storage{Path: p, TotalKB: int64(st.Blocks) * bs / 1024, FreeKB: int64(st.Bavail) * bs / 1024}
}

type Macs struct {
	Ethernet *string `json:"ethernet"`
	WiFi     *string `json:"wifi"`
	Active   *string `json:"active"`
}

func readMacs() Macs {
	mac := func(iface string) *string {
		if s, ok := readText("/sys/class/net/" + iface + "/address"); ok {
			v := strings.ToLower(strings.TrimSpace(s))
			return &v
		}
		return nil
	}
	up := func(iface string) bool {
		s, ok := readText("/sys/class/net/" + iface + "/operstate")
		return ok && strings.TrimSpace(s) == "up"
	}
	m := Macs{Ethernet: mac("eth0"), WiFi: mac("wlan0")}
	switch {
	case up("eth0"):
		m.Active = m.Ethernet
	case up("wlan0"):
		m.Active = m.WiFi
	case m.Ethernet != nil:
		m.Active = m.Ethernet
	default:
		m.Active = m.WiFi
	}
	return m
}

/* ------------------------------------------------------------ info / state */

var (
	infoMu    sync.Mutex
	infoCache map[string]any
)

func getInfo(cfg Config) map[string]any {
	infoMu.Lock()
	defer infoMu.Unlock()
	if infoCache != nil {
		return infoCache
	}
	sys, err := luna("luna://com.webos.service.tv.systemproperty/getSystemInfo",
		map[string]any{"keys": []string{"modelName", "firmwareVersion", "sdkVersion", "boardType"}},
		lunaOpts{strict: true})
	if err != nil {
		logf("getSystemInfo failed: %v", err)
		sys = map[string]any{}
	}
	macs := readMacs()
	host, _ := os.Hostname()
	id := host
	if macs.Ethernet != nil {
		id = strings.ReplaceAll(*macs.Ethernet, ":", "")
	} else if macs.WiFi != nil {
		id = strings.ReplaceAll(*macs.WiFi, ":", "")
	}
	var release *string
	if r, ok := readText("/etc/starfish-release"); ok {
		r = strings.TrimSpace(r)
		release = &r
	}
	info := map[string]any{
		"bridge_version": version,
		"model":          sys["modelName"],
		"firmware":       sys["firmwareVersion"],
		"sdk_version":    sys["sdkVersion"],
		"board":          sys["boardType"],
		"webos_release":  release,
		"mac":            macs,
		"device_id":      id,
		"hostname":       host,
		"allow_shell":    cfg.AllowShell,
		"home_apps":      sortedKeys(homeApps()),
		"remote_paired":  remotePaired(),
	}
	if sys["modelName"] != nil {
		infoCache = info // only cache a complete answer
	}
	return info
}

/* ------------------------------------------------ keep awake (Always Ready) */
// LG's "Always Ready" (settings key general.alwaysOn, 2022+ models) makes the
// power button park the TV in Active Standby (screen off, system and network
// running) instead of suspending to RAM. We never refuse tvpower's suspend
// votes: doing that makes the TV cut power entirely. The value type differs
// between firmwares, so we write back the type we read.

var (
	kaMu     sync.Mutex
	kaRaw    any
	kaKnown  bool
	kaReadAt time.Time
)

func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case float64:
		return t != 0
	case string:
		return t == "on" || t == "1" || t == "true"
	}
	return false
}

// readKeepAwake returns (raw value, present).
func readKeepAwake(force bool) (any, bool) {
	kaMu.Lock()
	defer kaMu.Unlock()
	if !force && !kaReadAt.IsZero() && time.Since(kaReadAt) < time.Minute {
		return kaRaw, kaKnown
	}
	kaReadAt = time.Now()
	res, err := luna("luna://com.webos.settingsservice/getSystemSettings",
		map[string]any{"category": "general", "keys": []string{"alwaysOn"}}, lunaOpts{strict: true})
	kaRaw, kaKnown = nil, false
	if err != nil {
		logf("reading alwaysOn failed: %v", err)
		return nil, false
	}
	if s, ok := res["settings"].(map[string]any); ok {
		if v, ok := s["alwaysOn"]; ok && v != nil {
			kaRaw, kaKnown = v, true
		}
	}
	return kaRaw, kaKnown
}

func writeKeepAwake(enabled bool) (any, error) {
	cur, ok := readKeepAwake(true)
	if !ok {
		return nil, errors.New("this TV has no Always Ready (alwaysOn) setting")
	}
	var val any
	switch cur.(type) {
	case string:
		val = map[bool]string{true: "on", false: "off"}[enabled]
	case float64:
		val = map[bool]int{true: 1, false: 0}[enabled]
	default:
		val = enabled
	}
	if _, err := luna("luna://com.webos.settingsservice/setSystemSettings",
		map[string]any{"category": "general", "settings": map[string]any{"alwaysOn": val}}, lunaOpts{strict: true}); err != nil {
		return nil, err
	}
	logf("Always Ready (alwaysOn) set to %v", enabled)
	v, _ := readKeepAwake(true)
	return v, nil
}

func getState(cfg Config) map[string]any {
	power, app := live.snapshot()
	ka, known := readKeepAwake(false)
	var keepAwake any
	if known {
		keepAwake = truthy(ka)
	}
	var uptime any
	if s, ok := readText("/proc/uptime"); ok {
		if f := strings.Fields(s); len(f) > 0 {
			v, _ := strconv.ParseFloat(f[0], 64)
			uptime = int64(v)
		}
	}
	return map[string]any{
		"power":         power,
		"app":           app,
		"media":         live.mediaSnapshot(),
		"keep_awake":    keepAwake,
		"temperature_c": readTemperature(),
		"memory":        readMemory(),
		"load":          readLoad(),
		"boot_time":     readBootTime(),
		"uptime_s":      uptime,
		"storage":       readStorage(cfg.StoragePath),
		"audio":         readAudio(),
	}
}

/* ----------------------------------------------------------- apps & power */

type AppInfo struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// listApps returns the apps a person can see on the home screen, by title.
func listApps() ([]AppInfo, error) {
	res, err := lunaAny([]string{
		"luna://com.webos.applicationManager/listApps",
		"luna://com.webos.service.applicationmanager/listApps",
	}, nil, lunaOpts{})
	if err != nil {
		return nil, err
	}
	var out []AppInfo
	apps, _ := res["apps"].([]any)
	for _, a := range apps {
		am, ok := a.(map[string]any)
		if !ok {
			continue
		}
		id, _ := am["id"].(string)
		title, _ := am["title"].(string)
		if id == "" || title == "" {
			continue
		}
		if v, ok := am["visible"].(bool); ok && !v {
			continue // system services and hidden helpers
		}
		out = append(out, AppInfo{ID: id, Title: title})
	}
	sort.Slice(out, func(i, j int) bool {
		ti, tj := strings.ToLower(out[i].Title), strings.ToLower(out[j].Title)
		if ti == tj {
			return out[i].ID < out[j].ID
		}
		return ti < tj
	})
	return out, nil
}

func currentPowerState() string {
	p, _ := live.snapshot()
	if p == nil || p.State == nil {
		return ""
	}
	return *p.State
}

// waitForActive waits for the power subscription to report "Active".
func waitForActive(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if currentPowerState() == "Active" {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return currentPowerState() == "Active"
}

// powerOn brings the screen back from Active Standby (power/powerOn) or from
// Screen Off (turnOnScreen). Returns whether it had to wake anything.
func powerOn() (bool, error) {
	switch currentPowerState() {
	case "Active Standby":
		if _, err := luna("luna://com.webos.service.tvpower/power/powerOn",
			map[string]any{"reason": "remoteKey"}, lunaOpts{strict: true}); err != nil {
			return false, err
		}
	case "Screen Off":
		if _, err := luna("luna://com.webos.service.tvpower/power/turnOnScreen",
			map[string]any{}, lunaOpts{strict: true}); err != nil {
			return false, err
		}
	default:
		// Active, Screen Saver (launching an app dismisses it; turnOnScreen
		// refuses there), or unknown: nothing to wake.
		return false, nil
	}
	logf("woke TV from %s", currentPowerState())
	if !waitForActive(20 * time.Second) {
		return true, errors.New("TV did not report Active within 20 s")
	}
	return true, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// seenSince reports whether app id came to the front at or after t.
func seenSince(id string, t time.Time) bool {
	live.mu.Lock()
	defer live.mu.Unlock()
	at, ok := live.appSeenAt[id]
	return ok && !at.Before(t)
}

func currentApp() string {
	_, a := live.snapshot()
	if a == nil {
		return ""
	}
	return a.ID
}

// The home screen: LG's own, plus whatever Homebrew Channel's home chooser
// (org.webosbrew.homechooser) made the home app, e.g. Luma.
var homeChooserFile = envOr("HASSBRIDGE_HOME_FILE", "/var/lib/webosbrew/homechooser/home")

func homeApps() map[string]bool {
	apps := map[string]bool{"com.webos.app.home": true}
	if b, err := os.ReadFile(homeChooserFile); err == nil {
		if id := strings.TrimSpace(string(b)); id != "" {
			apps[id] = true
		}
	}
	return apps
}

type LaunchOutcome struct {
	Opened      bool   `json:"opened"`       // the app reached the foreground
	Relaunched  int    `json:"relaunched"`   // times we took focus back
	DisplacedBy string `json:"displaced_by"` // what holds focus at the end, if not the app
}

// guardFocus runs after a wake. Home-screen launchers (LG's, or e.g. Luma via
// the home chooser) reopen themselves when the TV wakes, a moment after our
// launch. For a short window, watch the foreground app and relaunch the
// target when focus goes to something we should reclaim from:
//
//	reclaim "home": only from a home-screen app (default)
//	reclaim "any":  from any app
//	reclaim "off":  never; just report
//
// launchedAt is when the app was launched: a fast home screen can take focus
// back before the launch call even returns, so "opened" counts any moment the
// app was in front since then, not only what the watch loop saw.
func guardFocus(id string, params map[string]any, reclaim string, launchedAt time.Time, window time.Duration, maxRelaunch int) LaunchOutcome {
	home := homeApps()
	shouldReclaim := func(cur string) bool {
		switch reclaim {
		case "off":
			return false
		case "any":
			return cur != ""
		default:
			return home[cur]
		}
	}
	var out LaunchOutcome
	seenNow := seenSince(id, launchedAt) // it may already have come and gone
	out.Opened = seenNow
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		cur := currentApp()
		switch {
		case cur == id:
			out.Opened, seenNow = true, true
		case seenNow && shouldReclaim(cur) && out.Relaunched < maxRelaunch:
			logf("%s took focus from %s after wake; relaunching", cur, id)
			if launchApp(id, params) != nil {
				out.Relaunched = maxRelaunch // launching fails: stop trying
				continue
			}
			out.Relaunched++
			seenNow = false
			deadline = time.Now().Add(window) // give the relaunch its own window
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !out.Opened && shouldReclaim(currentApp()) && out.Relaunched < maxRelaunch {
		logf("%s never reached the foreground after wake; launching again", id)
		if launchApp(id, params) == nil {
			out.Relaunched++
			for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
				if currentApp() == id {
					out.Opened = true
					break
				}
			}
		}
	}
	if cur := currentApp(); cur != id {
		out.DisplacedBy = cur
	}
	return out
}

func launchApp(id string, params map[string]any) error {
	payload := map[string]any{"id": id}
	if len(params) > 0 {
		payload["params"] = params
	}
	_, err := lunaAny([]string{
		"luna://com.webos.applicationManager/launch",
		"luna://com.webos.service.applicationmanager/launch",
	}, payload, lunaOpts{})
	if err == nil {
		logf("launched %s", id)
	}
	return err
}

/* ---------------------------------------------------------- audio & inputs */

type AudioState struct {
	Volume     int    `json:"volume"`
	Max        int    `json:"max"`
	Muted      bool   `json:"muted"`
	Output     string `json:"output"`
	LevelKnown bool   `json:"level_known"` // false when an external device (ARC/optical) owns the level
}

func numberOf(v any) (int, bool) {
	switch t := v.(type) {
	case float64:
		return int(t), true
	case string:
		n, err := strconv.Atoi(t)
		return n, err == nil
	}
	return 0, false
}

func readAudio() *AudioState {
	res, err := lunaAny([]string{
		"luna://com.webos.service.audio/master/getVolume",
		"luna://com.webos.audio/getVolume",
	}, map[string]any{}, lunaOpts{timeout: 5 * time.Second})
	if err != nil {
		return nil
	}
	src := res
	if vs, ok := res["volumeStatus"].(map[string]any); ok { // webOS 5+
		src = vs
	}
	a := &AudioState{Max: 100}
	if n, ok := numberOf(src["volume"]); ok {
		a.Volume = n
	}
	if n, ok := numberOf(src["maxVolume"]); ok && n > 0 {
		a.Max = n
	}
	for _, k := range []string{"muteStatus", "muted", "mute"} {
		if b, ok := src[k].(bool); ok {
			a.Muted = b
			break
		}
	}
	a.Output, _ = src["soundOutput"].(string)
	if a.Output == "" {
		if sc, ok := res["scenario"].(string); ok && strings.Contains(sc, "_ext_") {
			a.Output = "external"
		}
	}
	a.LevelKnown = !strings.HasPrefix(a.Output, "external")
	return a
}

func volumeStep(up bool) error {
	m := map[bool]string{true: "volumeUp", false: "volumeDown"}[up]
	_, err := lunaAny([]string{
		"luna://com.webos.service.audio/master/" + m,
		"luna://com.webos.audio/" + m,
	}, map[string]any{}, lunaOpts{})
	return err
}

func setMute(mute bool) error {
	if _, err := luna("luna://com.webos.service.audio/master/muteVolume",
		map[string]any{"muteVolume": mute}, lunaOpts{strict: true}); err == nil {
		return nil
	}
	_, err := luna("luna://com.webos.audio/setMuted", map[string]any{"muted": mute}, lunaOpts{strict: true})
	return err
}

func setVolume(level int) error {
	_, err := luna("luna://com.webos.service.audio/master/setVolume",
		map[string]any{"volume": level}, lunaOpts{strict: true})
	return err
}

type InputInfo struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	AppID     string `json:"app_id"`
	Connected bool   `json:"connected"`
}

func listInputs() ([]InputInfo, error) {
	res, err := luna("luna://com.webos.service.eim/getAllInputStatus", map[string]any{}, lunaOpts{strict: true})
	if err != nil {
		return nil, err
	}
	var out []InputInfo
	devs, _ := res["devices"].([]any)
	for _, d := range devs {
		dm, ok := d.(map[string]any)
		if !ok {
			continue
		}
		in := InputInfo{}
		in.ID, _ = dm["id"].(string)
		in.Label, _ = dm["label"].(string)
		in.AppID, _ = dm["appId"].(string)
		in.Connected, _ = dm["connected"].(bool)
		if in.AppID == "" {
			continue
		}
		if in.Label == "" {
			in.Label = in.ID
		}
		out = append(out, in)
	}
	return out, nil
}

// powerOff puts the TV in standby (Active Standby with Always Ready on).
// Never tvpower's shutDown: that is a full power-off that Wake-on-LAN can't undo.
func powerOff() error {
	_, err := luna("luna://com.webos.service.tvpower/power/powerOff",
		map[string]any{"reason": "remoteKey"}, lunaOpts{strict: true})
	return err
}

/* ---------------------------------------------------------------- actions */

var captureMu sync.Mutex

func captureScreen(cfg Config, method string, w, h int) ([]byte, error) {
	captureMu.Lock()
	defer captureMu.Unlock()
	if method != "DISPLAY" && method != "SCREEN" {
		method = cfg.ScreenshotMethod
	}
	if w <= 0 || h <= 0 || w > 3840 || h > 2160 {
		w, h = 1280, 720
	}
	_ = os.MkdirAll(runDir, 0o700)
	file := filepath.Join(runDir, "capture.jpg")
	defer os.Remove(file)
	_, err := lunaAny([]string{
		"luna://com.webos.service.capture/executeOneShot",
		"luna://com.webos.service.tv.capture/executeOneShot",
	}, map[string]any{"path": file, "method": method, "format": "JPG", "width": w, "height": h},
		lunaOpts{timeout: 10 * time.Second})
	if err != nil {
		return nil, err
	}
	return os.ReadFile(file)
}

func toast(cfg Config, msg string) error {
	if len(msg) > 1000 {
		msg = msg[:1000]
	}
	id := cfg.ToastAppID
	if id == "" {
		id = "webosbrew"
	}
	_, err := luna("luna://com.webos.notification/createToast",
		map[string]any{"sourceId": id, "message": msg}, lunaOpts{appID: id, strict: true})
	return err
}

func reboot() {
	if _, err := luna("luna://com.webos.service.sleep/shutdown/machineReboot",
		map[string]any{"reason": "remoteKey"}, lunaOpts{appID: "webosbrew", strict: true}); err != nil {
		logf("machineReboot failed (%v), falling back to reboot", err)
		_ = exec.Command(findBinary("reboot", []string{"/sbin/reboot", "/usr/sbin/reboot", "/bin/reboot"})).Run()
	}
}

func lunaAllowed(cfg Config, uri string) bool {
	for _, pat := range cfg.LunaAllow {
		switch {
		case pat == "*":
			return true
		case strings.HasSuffix(pat, "*") && strings.HasPrefix(uri, strings.TrimSuffix(pat, "*")):
			return true
		case pat == uri:
			return true
		}
	}
	return false
}

type shellResult struct {
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

func runShell(command string, timeout time.Duration) shellResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	var so, se limitedBuffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	r := shellResult{Stdout: so.String(), Stderr: se.String()}
	if ctx.Err() == context.DeadlineExceeded {
		r.TimedOut, r.ExitCode = true, -1
	} else if ee, ok := err.(*exec.ExitError); ok {
		r.ExitCode = ee.ExitCode()
	} else if err != nil {
		r.ExitCode, r.Stderr = -1, r.Stderr+err.Error()
	}
	return r
}

type limitedBuffer struct{ bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := 1<<20 - b.Len(); room > 0 {
		if len(p) > room {
			b.Buffer.Write(p[:room])
		} else {
			b.Buffer.Write(p)
		}
	}
	return len(p), nil
}

var _ = fmt.Sprintf
