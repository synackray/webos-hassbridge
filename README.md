# webos-hassbridge

The TV half of **webOS Bridge**: a headless service for **rooted** LG webOS TVs that lets Home Assistant monitor and manage the TV. It's a single static Go binary with no UI and no dependencies on the TV.

The Home Assistant half is [ha-webos-bridge](https://github.com/synackray/ha-webos-bridge).

```
 ┌──────────── LG TV (rooted) ─────────────┐                    ┌─────── Home Assistant ────────┐
 │  hassbridge  (this repo)                │   HTTPS, TLS 1.3   │  ha-webos-bridge               │
 │  • luna-send subscriptions (power, app) │ ◀────────────────▶ │  • sensors / buttons / switch │
 │  • /proc + /sys metrics                 │  mutual auth with  │  • camera, notify (toasts)    │
 │  • started at boot by Homebrew Channel  │  pinned certs      │  • luna_call / run_command    │
 └─────────────────────────────────────────┘                    └───────────────────────────────┘
          paired once with a code shown on the TV — the code never crosses the network
```

Built for an LG OLED77G36LA (G3, webOS 23). It should work on other rooted webOS TVs from 2022 on; older models lack *Always Ready*.

## Install

Requirements: a rooted TV with Homebrew Channel, *Root status: ok* and SSH enabled.

Download `hassbridge-<version>.tar.gz` from [Releases](../../releases), then from your computer:

```sh
ssh root@<TV-IP> 'rm -rf /tmp/hb && mkdir -p /tmp/hb && tar xz -C /tmp/hb && sh /tmp/hb/hassbridge-*/install.sh' \
  < hassbridge-<version>.tar.gz
```

The installer:

- picks the right binary for the TV's CPU and installs it to `/home/root/hassbridge/`
- registers a Homebrew Channel boot hook at `/var/lib/webosbrew/init.d/hassbridge`
- generates the TV's TLS identity on first run
- starts the service under a small supervisor that restarts it if it exits
- prints the TV's certificate fingerprint

Re-running it upgrades in place and keeps the identity, config and paired clients.

Then add **webOS Bridge** in Home Assistant. A pairing code appears on the TV.

To remove it: `ssh root@<TV-IP> sh /home/root/hassbridge/uninstall.sh`

## Commands (on the TV)

```sh
/home/root/hassbridge/hassbridge pair-code      # the live pairing code, if the screen is off
/home/root/hassbridge/hassbridge clients        # paired clients
/home/root/hassbridge/hassbridge unpair --all   # revoke (or by name / fingerprint prefix); takes effect at once
/home/root/hassbridge/hassbridge fingerprint    # this TV's certificate fingerprint
/home/root/hassbridge/hassbridge version
```

Log: `/tmp/hassbridge.log` (in RAM, auto-trimmed). Restart: `kill $(cat /tmp/hassbridge.pid); /var/lib/webosbrew/init.d/hassbridge`. Disable autostart without uninstalling: `touch /home/root/hassbridge/disabled`.

## Configuration

`/home/root/hassbridge/config.json` is created on first start. Restart after editing.

| Key | Default | |
|---|---|---|
| `port` | `9877` | |
| `bind` | `0.0.0.0` | Set to the TV's LAN IP to avoid other interfaces. |
| `allowShell` | `false` | Enables `POST /exec` (`run_command` in HA). |
| `lunaAllow` | `["*"]` | Luna URIs `POST /luna` may call: exact URIs or prefixes ending in `*`. `[]` disables raw luna calls. |
| `allowFrom` | `[]` (any) | Source IPs/CIDRs allowed to connect, e.g. `["192.168.1.10"]`. |
| `toastAppId` | `webosbrew` | Source app ID for toasts. |
| `screenshotMethod` | `DISPLAY` | `DISPLAY` or `SCREEN`. |
| `storagePath` | `/media/developer` | Filesystem reported as free storage. |

The built-in features (state, toasts, screenshot, reboot, Always Ready) don't go through `lunaAllow`, so you can lock raw luna calls down without losing anything, for example:

```json
"lunaAllow": ["luna://com.webos.service.tvpower/*"]
```

## Security

### Pairing protocol

1. The TV generates a self-signed ECDSA P-256 certificate on first run; the key never leaves `/home/root/hassbridge/server.key` (0600). Home Assistant generates its own client certificate in the same way.
2. HA connects over TLS 1.3 and calls `POST /pair/start`. The TV generates an **80-bit code** (16 Crockford base32 characters), shows it only as an on-screen toast (with the requester's IP) and in a root-only file for `hassbridge pair-code`, and returns a pairing ID and a nonce.
3. HA sends `client_mac = HMAC-SHA256(K, "client\n" ‖ transcript)`, where `K = HMAC-SHA256(code, "hassbridge pairing v1")` and the transcript covers the pairing ID, both certificate fingerprints, both nonces and the client name. **The code itself is never sent.**
4. The TV builds the transcript from what it actually observes: its own certificate, and the client certificate presented in *this* TLS handshake. If the MAC matches, it pins the client fingerprint and returns `server_mac`, which HA verifies before pinning the TV certificate.

After that, every request is **mutual TLS 1.3**. HA trusts only the pinned TV certificate, and the TV serves only pinned client certificates. Only `/health` and `/pair/*` answer anything else.

### Threat model

| Threat | Result |
|---|---|
| Unpaired client on the LAN | `401` on everything but `/health` and pairing. Plain HTTP and TLS ≤ 1.2 are refused. |
| Passive sniffing | TLS 1.3 with forward secrecy; the code never appears on the wire. |
| Man in the middle during pairing | Each side sees a different certificate, so the transcripts differ and both MACs fail. |
| Brute-forcing the code | 2⁸⁰ offline; online, a code allows 3 attempts and expires after 3 minutes, and at most 10 codes can be issued per 10 minutes. |
| Fake TV | Can't produce `server_mac` without the code; HA refuses. |
| TV reinstalled | New certificate, so HA refuses it and asks you to re-pair. |
| Compromised or leaked HA | Has a paired key: revoke with `hassbridge unpair`. Limit the blast radius with `allowShell: false`, a narrow `lunaAllow` and `allowFrom`. |

The service runs as root, because the luna services it uses require it.

## Staying reachable while the TV is off

With LG's *Always Ready* (`general.alwaysOn`) enabled, the power button parks the TV in **Active Standby** (screen off, system running) instead of suspending it. The bridge then stays reachable. The HA integration has a switch for this, or you can call `POST /keep-awake`.

- The bridge never refuses the TV's suspend votes, because doing so makes the TV cut power entirely.
- Panel maintenance still runs in Active Standby.
- Standby draw is roughly 12 W or more, against under 1 W when suspended.

The [ha-webos-bridge README](https://github.com/synackray/ha-webos-bridge#staying-reachable-while-the-tv-is-off) covers this in more detail.

## HTTP API

| | |
|---|---|
| `GET /health` | `{"ok":true,"version":…}` (no auth) |
| `POST /pair/start` `{"client_name"}` | → `pairing_id`, `tv_nonce`, `expires_in`, `displayed` (no auth) |
| `POST /pair/finish` `{"pairing_id","client_name","client_nonce","client_mac"}` | → `server_mac` (no auth; the MAC is checked against this connection's client cert) |
| `GET /info` | Model, firmware, MACs, device ID, versions |
| `GET /state` | Power, foreground app, keep_awake, temperature, memory, load, boot time, storage |
| `GET /events` | Server-sent events: `event: update` with `{power, app}`; `: ping` every 15 s |
| `GET /screenshot?width=&height=&method=` | JPEG |
| `POST /toast` `{"message"}` | |
| `POST /keep-awake` `{"enabled"}` | Always Ready on/off |
| `GET /apps` | Visible apps: `[{"id","title"}]`, sorted by title |
| `POST /power-on` | Wake the screen from Active Standby (`power/powerOn`) or Screen Off (`turnOnScreen`); waits for `Active` |
| `POST /launch` `{"app_id","wake"?,"guard"?,"reclaim"?,"params"?}` | Open an app; with `wake` (default true) powers on first and waits for `Active`. After a wake (or with `guard`) it watches the foreground for 6 s and relaunches when focus is taken: `reclaim` is `home` (default: only from the home screen, i.e. `com.webos.app.home` or the app set by Homebrew Channel's home chooser), `any` or `off`. Answers with `opened`, `relaunched` and `displaced_by` |
| `GET /inputs` | HDMI inputs: `[{"id","label","app_id","connected"}]` |
| `POST /power-off` | Standby (`power/powerOff`). Never the full `shutDown` |
| `POST /volume` `{"action":"up"\|"down"\|"mute"\|"set","mute"?,"level"?}` | Volume step, mute, or level; answers with the new `audio` state |
| `POST /reboot` | |
| `POST /luna` `{"uri","payload","app_id"?,"timeout"?}` | Subject to `lunaAllow` |
| `POST /exec` `{"command","timeout"?}` | Only with `allowShell` |

## Building

Requires Go 1.21 or later; standard library only.

```sh
make test       # vet + unit tests (including a pairing test vector shared with the HA integration)
make build      # dist/bin/hassbridge-linux-{arm,arm64,amd64}
make package    # dist/hassbridge-<version>.tar.gz, the release tarball
```

Pushing a `v*` tag builds and publishes a release with the tarball and `SHA256SUMS`.

The end-to-end tests, which run a real Home Assistant against this binary, live in [ha-webos-bridge](https://github.com/synackray/ha-webos-bridge).

## License

MIT
