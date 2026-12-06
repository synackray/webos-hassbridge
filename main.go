// hassbridge: headless Home Assistant bridge for rooted LG webOS TVs.
//
// A single static binary. It serves a small HTTPS API (TLS 1.3, mutual
// authentication with pinned certificates) that the `webos_bridge` Home
// Assistant integration talks to. Clients are admitted only through a
// one-time pairing code shown on the TV; the code itself never crosses the
// network.
//
// Usage:
//
//	hassbridge [serve]        run the service
//	hassbridge pair-code      print the active pairing code (if a pairing is in progress)
//	hassbridge clients        list paired clients
//	hassbridge unpair NAME    remove a paired client (NAME, fingerprint prefix, or --all)
//	hassbridge version
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

var version = "dev" // set at build time: -ldflags "-X main.version=..."

// Config is /home/root/hassbridge/config.json.
type Config struct {
	Port             int      `json:"port"`
	Bind             string   `json:"bind"`
	AllowShell       bool     `json:"allowShell"`
	LunaAllow        []string `json:"lunaAllow"`
	AllowFrom        []string `json:"allowFrom"`
	ToastAppID       string   `json:"toastAppId"`
	ScreenshotMethod string   `json:"screenshotMethod"`
	StoragePath      string   `json:"storagePath"`
}

func defaultConfig() Config {
	return Config{
		Port:             9877,
		Bind:             "0.0.0.0",
		AllowShell:       false,
		LunaAllow:        []string{"*"},
		AllowFrom:        nil,
		ToastAppID:       "webosbrew",
		ScreenshotMethod: "DISPLAY",
		StoragePath:      "/media/developer",
	}
}

// Paths. Overridable through the environment for testing.
var (
	stateDir   = envOr("HASSBRIDGE_DIR", "/home/root/hassbridge")
	runDir     = envOr("HASSBRIDGE_RUN", "/tmp/hassbridge")
	lunaSend   = envOr("LUNA_SEND", "luna-send")
	sysfsRoot  = os.Getenv("HASSBRIDGE_SYSFS")
	configPath = filepath.Join(stateDir, "config.json")
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func loadConfig() (Config, error) {
	cfg := defaultConfig()
	b, err := os.ReadFile(configPath)
	if os.IsNotExist(err) {
		return cfg, writeJSON(configPath, cfg, 0o600)
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", configPath, err)
	}
	return cfg, nil
}

func writeJSON(path string, v any, mode os.FileMode) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "serve", "fingerprint", "unpair":
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			log.Fatal(err)
		}
	}
	switch cmd {
	case "serve":
		cfg, err := loadConfig()
		if err != nil {
			log.Fatal(err)
		}
		if err := serve(cfg); err != nil {
			log.Fatal(err)
		}
	case "pair-code":
		b, err := os.ReadFile(filepath.Join(runDir, "pairing-code"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "no pairing in progress (start one from Home Assistant)")
			os.Exit(1)
		}
		fmt.Println(strings.TrimSpace(string(b)))
	case "clients":
		cs := loadClients()
		if len(cs) == 0 {
			fmt.Println("no paired clients")
		}
		for _, c := range cs {
			fmt.Printf("%-40s %s  paired %s\n", c.Name, c.Fingerprint[:16], c.PairedAt)
		}
	case "unpair":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: hassbridge unpair NAME|FINGERPRINT-PREFIX|--all")
			os.Exit(2)
		}
		n, err := unpair(os.Args[2])
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("removed %d client(s)\n", n)
	case "fingerprint":
		_, fp, err := loadOrCreateServerCert()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(formatFP(fp))
	case "version", "--version":
		fmt.Println(version)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		os.Exit(2)
	}
}
