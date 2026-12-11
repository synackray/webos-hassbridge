package main

// Homebrew app updates.
//
// The bridge reads the Homebrew apps installed on the TV, checks the
// configured repositories (webosbrew's by default) in the background, and
// updates an app through the Homebrew Channel's own install service:
// luna://org.webosbrew.hbchannel.service/install {ipkUrl, ipkHash, id}. That
// service downloads the package, checks it against the repository's SHA-256
// and installs it, exactly as pressing Update in the Homebrew Channel does
// (including the Channel's careful self-update, which keeps root).
//
// Limits: only apps that are already installed, only to the version a
// configured repository lists, never the app on screen, one at a time.

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultRepo = "https://repo.webosbrew.org/api/apps.json"

var (
	hbAppsDir    = envOr("HASSBRIDGE_HB_APPS", "/media/developer/apps/usr/palm/applications")
	hbServiceDir = "/media/developer/apps/usr/palm/services/org.webosbrew.hbchannel.service"
	hbCheckEvery = 6 * time.Hour
	hbMinRecheck = envSeconds("HASSBRIDGE_HB_RECHECK", 10*time.Minute) // on-demand checks, at most this often
	hbStartDelay = envSeconds("HASSBRIDGE_HB_START_DELAY", 20*time.Second)
	hbInstallMax = 15 * time.Minute
	sha256Re     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// HomebrewApp is one installed Homebrew app and what the repositories offer.
type HomebrewApp struct {
	ID              string        `json:"id"`
	Title           string        `json:"title"`
	Installed       string        `json:"installed"`
	Latest          string        `json:"latest,omitempty"`
	UpdateAvailable bool          `json:"update_available"`
	Repo            string        `json:"repo,omitempty"`
	ReleaseURL      string        `json:"release_url,omitempty"`
	IconURL         string        `json:"icon_url,omitempty"`
	Size            int64         `json:"size,omitempty"`
	Installing      *InstallState `json:"installing,omitempty"`
}

// InstallState is an install in progress, or how the last one ended.
type InstallState struct {
	Status   string `json:"status"`
	Progress *int   `json:"progress,omitempty"`
	Error    string `json:"error,omitempty"`
	Done     bool   `json:"done"`
	Version  string `json:"version"`
}

type repoPackage struct {
	ID, Title, Version, IPKURL, SHA256, Icon, Source, Repo string
	Size                                                   int64
}

type homebrewState struct {
	mu        sync.Mutex
	repos     map[string]repoPackage // by app id
	checkedAt time.Time
	checkErr  []string
	checking  bool
	installs  map[string]*InstallState // by app id
	busy      string                   // app being installed
}

var homebrew = &homebrewState{repos: map[string]repoPackage{}, installs: map[string]*InstallState{}}

// envSeconds: a duration from the environment in seconds (for tests), or def.
func envSeconds(name string, def time.Duration) time.Duration {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	return def
}

/* ------------------------------------------------------------ installed */

type appInfo struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Version string `json:"version"`
}

func installedHomebrewApps() []appInfo {
	dirs, _ := os.ReadDir(hbAppsDir)
	var apps []appInfo
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(hbAppsDir, d.Name(), "appinfo.json"))
		if err != nil {
			continue
		}
		var a appInfo
		if json.Unmarshal(b, &a) != nil || a.ID == "" || a.Version == "" {
			continue
		}
		apps = append(apps, a)
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].ID < apps[j].ID })
	return apps
}

/* ---------------------------------------------------------- repositories */

func homebrewRepos(cfg Config) []string {
	if cfg.HomebrewRepos != nil {
		return cfg.HomebrewRepos
	}
	return []string{defaultRepo}
}

// repoURLAllowed: HTTPS, or plain HTTP to the TV itself (tests, a local mirror).
func repoURLAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" {
		ip := net.ParseIP(u.Hostname())
		return u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	}
	return false
}

var repoClient = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
	TLSClientConfig: &tls.Config{RootCAs: certPool(), MinVersion: tls.VersionTLS12},
	Proxy:           http.ProxyFromEnvironment,
}}

// certPool: the system's roots plus the ones the Homebrew Channel ships
// (older webOS root stores are missing current CAs).
func certPool() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	files, _ := filepath.Glob(filepath.Join(hbServiceDir, "certs", "*"))
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil {
			pool.AppendCertsFromPEM(b)
		}
	}
	return pool
}

type repoPage struct {
	Paging struct {
		NextURL string `json:"nextUrl"`
	} `json:"paging"`
	Packages []struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		IconURI  string `json:"iconUri"`
		Manifest struct {
			ID        string `json:"id"`
			Version   string `json:"version"`
			Title     string `json:"title"`
			SourceURL string `json:"sourceUrl"`
			IPKURL    string `json:"ipkUrl"`
			IPKSize   int64  `json:"ipkSize"`
			IPKHash   struct {
				SHA256 string `json:"sha256"`
			} `json:"ipkHash"`
		} `json:"manifest"`
	} `json:"packages"`
}

func fetchRepo(ctx context.Context, repo string) (map[string]repoPackage, error) {
	out := map[string]repoPackage{}
	next := repo
	for page := 0; next != "" && page < 20; page++ {
		req, _ := http.NewRequestWithContext(ctx, "GET", next, nil)
		req.Header.Set("User-Agent", "hassbridge/"+version)
		resp, err := repoClient.Do(req)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		var p repoPage
		if err := json.Unmarshal(body, &p); err != nil {
			return nil, fmt.Errorf("not a Homebrew repository: %w", err)
		}
		for _, pk := range p.Packages {
			m := pk.Manifest
			id := m.ID
			if id == "" {
				id = pk.ID
			}
			hash := strings.ToLower(m.IPKHash.SHA256)
			if id == "" || m.Version == "" || !sha256Re.MatchString(hash) || !strings.HasPrefix(m.IPKURL, "https://") && !repoURLAllowed(m.IPKURL) {
				continue // incomplete or unsafe entry: skip it
			}
			title := pk.Title
			if title == "" {
				title = m.Title
			}
			out[id] = repoPackage{ID: id, Title: title, Version: m.Version, IPKURL: m.IPKURL, SHA256: hash,
				Icon: pk.IconURI, Source: m.SourceURL, Size: m.IPKSize, Repo: repo}
		}
		next = ""
		if p.Paging.NextURL != "" {
			base, _ := url.Parse(repo)
			if ref, err := url.Parse(p.Paging.NextURL); err == nil && base != nil {
				n := base.ResolveReference(ref).String()
				if repoURLAllowed(n) {
					next = n
				}
			}
		}
	}
	return out, nil
}

// checkRepos refreshes what the repositories offer. Earlier repositories win
// when two list the same app.
func checkRepos(cfg Config) {
	homebrew.mu.Lock()
	if homebrew.checking {
		homebrew.mu.Unlock()
		return
	}
	homebrew.checking = true
	homebrew.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	found := map[string]repoPackage{}
	var errs []string
	repos := homebrewRepos(cfg)
	for i := len(repos) - 1; i >= 0; i-- {
		repo := repos[i]
		if !repoURLAllowed(repo) {
			errs = append(errs, fmt.Sprintf("%s: only https repositories are allowed", repo))
			continue
		}
		pkgs, err := fetchRepo(ctx, repo)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", repo, err))
			continue
		}
		for id, p := range pkgs {
			found[id] = p
		}
	}
	homebrew.mu.Lock()
	if len(found) > 0 || len(errs) == 0 {
		homebrew.repos = found
	}
	homebrew.checkedAt = time.Now()
	homebrew.checkErr = errs
	homebrew.checking = false
	homebrew.mu.Unlock()
	if len(errs) > 0 {
		logf("homebrew: %s", strings.Join(errs, "; "))
	}
	live.broadcast(map[string]any{"homebrew_checked": time.Now().UTC().Format(time.RFC3339)})
}

func homebrewLoop(cfg Config) {
	time.Sleep(hbStartDelay) // let the TV settle after boot
	for {
		checkRepos(cfg)
		time.Sleep(hbCheckEvery)
	}
}

// requestCheck starts a check now unless one ran recently.
func requestCheck(cfg Config) bool {
	homebrew.mu.Lock()
	recent := time.Since(homebrew.checkedAt) < hbMinRecheck
	homebrew.mu.Unlock()
	if recent {
		return false
	}
	go checkRepos(cfg)
	return true
}

/* -------------------------------------------------------------- listing */

// newerVersion: whether b is a later version than a (dotted numbers, with
// non-numeric parts compared as text).
func newerVersion(a, b string) bool {
	pa, pb := splitVersion(a), splitVersion(b)
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y string
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x == y {
			continue
		}
		nx, ex := strconv.Atoi(x)
		ny, ey := strconv.Atoi(y)
		switch {
		case ex == nil && ey == nil:
			return ny > nx
		case x == "":
			return ey == nil || !strings.HasPrefix(y, "-") // 1.0 < 1.0.1
		case y == "":
			return false
		default:
			return y > x
		}
	}
	return false
}

func splitVersion(v string) []string {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	return strings.FieldsFunc(v, func(r rune) bool { return r == '.' || r == '_' || r == '+' })
}

func homebrewSnapshot() map[string]any {
	apps := installedHomebrewApps()
	homebrew.mu.Lock()
	defer homebrew.mu.Unlock()
	list := make([]HomebrewApp, 0, len(apps))
	for _, a := range apps {
		h := HomebrewApp{ID: a.ID, Title: a.Title, Installed: a.Version}
		if p, ok := homebrew.repos[a.ID]; ok {
			h.Latest, h.Repo, h.ReleaseURL, h.IconURL, h.Size = p.Version, p.Repo, p.Source, p.Icon, p.Size
			if p.Title != "" {
				h.Title = p.Title
			}
			h.UpdateAvailable = newerVersion(a.Version, p.Version)
		}
		if st, ok := homebrew.installs[a.ID]; ok {
			c := *st
			h.Installing = &c
		}
		list = append(list, h)
	}
	var checked any
	if !homebrew.checkedAt.IsZero() {
		checked = homebrew.checkedAt.UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"apps":       list,
		"checked_at": checked,
		"checking":   homebrew.checking,
		"errors":     homebrew.checkErr,
	}
}

/* ------------------------------------------------------------- updating */

var (
	errHBUnknown  = errors.New("not an installed Homebrew app")
	errHBNoUpdate = errors.New("no newer version in the configured repositories")
	errHBInUse    = errors.New("the app is open on the TV; close it or wait until the TV is in standby")
	errHBBusy     = errors.New("another Homebrew update is installing")
)

// startUpdate validates, then installs in the background. Progress is
// reported through homebrewSnapshot and pushed as {"homebrew": {...}} events.
func startUpdate(id string, force bool) (*InstallState, error) {
	var app *appInfo
	for _, a := range installedHomebrewApps() {
		if a.ID == id {
			a := a
			app = &a
		}
	}
	if app == nil {
		return nil, errHBUnknown
	}
	homebrew.mu.Lock()
	pkg, ok := homebrew.repos[id]
	if !ok || !newerVersion(app.Version, pkg.Version) {
		homebrew.mu.Unlock()
		return nil, errHBNoUpdate
	}
	if homebrew.busy != "" {
		homebrew.mu.Unlock()
		return nil, errHBBusy
	}
	if !force {
		if _, fg := live.snapshot(); fg != nil && fg.ID == id {
			homebrew.mu.Unlock()
			return nil, errHBInUse
		}
	}
	st := &InstallState{Status: "Starting…", Version: pkg.Version}
	homebrew.busy = id
	homebrew.installs[id] = st
	homebrew.mu.Unlock()

	logf("homebrew: updating %s %s -> %s", id, app.Version, pkg.Version)
	go runInstall(id, pkg)
	c := *st
	return &c, nil
}

func setInstall(id string, f func(*InstallState)) {
	homebrew.mu.Lock()
	st := homebrew.installs[id]
	if st == nil {
		homebrew.mu.Unlock()
		return
	}
	f(st)
	c := *st
	homebrew.mu.Unlock()
	live.broadcast(map[string]any{"homebrew": map[string]any{"id": id, "installing": c}})
}

func runInstall(id string, pkg repoPackage) {
	defer func() {
		homebrew.mu.Lock()
		homebrew.busy = ""
		homebrew.mu.Unlock()
	}()
	err := hbInstall(id, pkg)
	if err != nil {
		logf("homebrew: %s update failed: %v", id, err)
		setInstall(id, func(s *InstallState) { s.Done, s.Error, s.Status, s.Progress = true, err.Error(), "Failed", nil })
		return
	}
	// Confirm by reading the app's version again (the Channel's own
	// self-update restarts it, so allow a little time).
	deadline := time.Now().Add(90 * time.Second)
	for {
		for _, a := range installedHomebrewApps() {
			if a.ID == id && !newerVersion(a.Version, pkg.Version) {
				logf("homebrew: %s is now %s", id, a.Version)
				setInstall(id, func(s *InstallState) { s.Done, s.Status, s.Progress = true, "Installed", nil })
				return
			}
		}
		if time.Now().After(deadline) {
			setInstall(id, func(s *InstallState) {
				s.Done, s.Status, s.Error = true, "Failed", "the install finished but the app still reports its old version"
			})
			return
		}
		time.Sleep(2 * time.Second)
	}
}

// hbInstall asks the Homebrew Channel to install pkg and follows its progress.
func hbInstall(id string, pkg repoPackage) error {
	payload, _ := json.Marshal(map[string]any{"ipkUrl": pkg.IPKURL, "ipkHash": pkg.SHA256, "id": id})
	ctx, cancel := context.WithTimeout(context.Background(), hbInstallMax)
	defer cancel()
	cmd := exec.CommandContext(ctx, lunaSend, "-i", "luna://org.webosbrew.hbchannel.service/install", string(payload))
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		if rv, ok := m["returnValue"].(bool); ok && !rv {
			msg := fmt.Sprint(m["errorText"])
			if msg == "" || msg == "<nil>" {
				msg = "the Homebrew Channel refused the install"
			}
			return errors.New(msg)
		}
		text, _ := m["statusText"].(string)
		var pct *int
		if p, ok := m["progress"].(float64); ok {
			n := int(p)
			pct = &n
		}
		if text != "" {
			setInstall(id, func(s *InstallState) { s.Status, s.Progress = text, pct })
		}
		if f, _ := m["finished"].(bool); f {
			return nil
		}
		if text == "Self-update" {
			return nil // the Channel updates itself in a separate process
		}
	}
	if ctx.Err() != nil {
		return errors.New("the install took too long")
	}
	return errors.New("the Homebrew Channel stopped responding during the install")
}
