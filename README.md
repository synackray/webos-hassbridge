# webOS Bridge for rooted LG TVs (TV service)

> [!IMPORTANT]
> **This is an unofficial project for rooted TVs, and it has only been tested on one model:** an LG OLED77G36LA (2023 G3, webOS 23, firmware 03.31.45). It may work on other rooted LG TVs from 2022 onwards, but I can't confirm that. It is maintained by one person on a best-effort basis and is not affiliated with LG, Home Assistant or the webOS Homebrew project. Please report problems [here](https://github.com/synackray/webos-hassbridge/issues).

A small service that runs on a rooted LG webOS TV and lets Home Assistant monitor and control it. It is a single static binary with no UI and nothing to install on the TV besides itself.

This is the TV half. The Home Assistant half is [ha-webos-bridge](https://github.com/synackray/ha-webos-bridge), which you install through HACS.

```
 ┌──────────── LG TV (rooted) ─────────────┐                     ┌─────── Home Assistant ────────┐
 │  hassbridge (this repo)                 │   HTTPS, TLS 1.3    │  ha-webos-bridge               │
 │  - power, apps, inputs, volume          │ ◀─────────────────▶ │  - media player, app picker    │
 │  - system stats from /proc and /sys     │  mutual auth with   │  - sensors, buttons, switch    │
 │  - started at boot by Homebrew Channel  │  pinned certificates│  - toasts, luna and shell calls│
 └─────────────────────────────────────────┘                     └────────────────────────────────┘
        Paired once with a code shown on the TV. The code never crosses the network.
```

## What it does

- **Power:** reports the real power state (on, screen off, standby), wakes the TV from standby and puts it back into standby.
- **Apps and inputs:** lists installed apps and HDMI inputs, and opens any of them, turning the TV on first if needed.
- **Volume:** step up and down, mute, and set the level when the TV owns it.
- **Remote buttons:** arrows, OK, back, home, menu, playback and the rest of LG's buttons.
- **Playback:** whether the app in front is playing or paused, and play, pause, stop, rewind and fast-forward through webOS's media controls.
- **Homebrew app updates:** checks the Homebrew repository for newer versions of the apps you have, and installs them through the Homebrew Channel on request.
- **Stays reachable when off:** with LG's *Always Ready* enabled, the TV parks in Active Standby instead of suspending, so Home Assistant can still reach it.
- **System stats:** SoC temperature, memory, CPU load, free storage, last boot.
- **Extras:** on-screen toasts, screenshots, reboot, and (if you allow it) raw luna calls and shell commands.

Power, foreground app and play state changes are pushed to Home Assistant as they happen. Everything else is polled.

## Why this isn't in the Homebrew Channel

The Homebrew Channel installs and updates apps packaged as IPKs, from repositories such as the official [webOS Homebrew repository](https://www.webosbrew.org/develop/guides/publishing/). This service is a root daemon installed over SSH, not an IPK, so the Homebrew Channel can't manage it yet.

| Requirement                                   | webos-hassbridge          |
|-----------------------------------------------|---------------------------|
| Open source, for the repository's `main` pool | ✅ Met (MIT)              |
| Hosted releases                               | ✅ Met                    |
| Root allowed (`rootRequired` in the manifest) | ✅ Allowed by the repository |
| **Packaged as an IPK**                        | ❌ Not yet                |

Repackaging it as an IPK with a root service is planned. Until then:

### What this means for you

- **Install and update with the installer, over SSH.** The Homebrew Channel won't show this service or offer updates for it.
- **It runs as root.** The luna services it uses require it. Read [`scripts/install.sh`](scripts/install.sh) before you run it, it's short.
- **It starts from the Homebrew Channel's boot hook** (`/var/lib/webosbrew/init.d`), so the Homebrew Channel must stay installed and root must keep working.

## Requirements

- A rooted LG webOS TV with the Homebrew Channel, *Root status: ok* and SSH enabled.
- Home Assistant with [ha-webos-bridge](https://github.com/synackray/ha-webos-bridge) installed.
- For Wake-on-LAN from full standby: *Settings → General → Devices → External Devices → TV On With Mobile → Turn on via Wi-Fi* (this also covers wired LAN).

## Install

Download `hassbridge-<version>.tar.gz` and `SHA256SUMS` from [Releases](https://github.com/synackray/webos-hassbridge/releases), then run this from the same folder on your computer:

```bash
shasum -a 256 -c SHA256SUMS
ssh root@<tv-ip> 'rm -rf /tmp/hb && mkdir -p /tmp/hb && tar xz -C /tmp/hb && sh /tmp/hb/hassbridge-*/install.sh' \
  < hassbridge-<version>.tar.gz
```

With the GitHub CLI, the download is one line: `gh release download -R synackray/webos-hassbridge`.

The installer picks the right binary for the TV's CPU, installs it, registers the boot hook, starts the service and prints the TV's address, port and certificate fingerprint. Keep the fingerprint to hand for pairing.

Then add **webOS Bridge** in Home Assistant. A pairing code appears on the TV.

## Update

Run the same install command with the newer release. The installer replaces the binary and restarts the service. Your config, the TV's identity and paired clients are kept, so Home Assistant doesn't need to pair again.

## Uninstall

```bash
ssh root@<tv-ip> sh /home/root/hassbridge/uninstall.sh
```

This stops the service and removes the binary, its config, its identity and the boot hook. Remove the integration from Home Assistant as well.

## Commands

Run these on the TV over SSH:

```bash
/home/root/hassbridge/hassbridge pair-code      # the live pairing code, if the screen is off
/home/root/hassbridge/hassbridge clients        # paired clients
/home/root/hassbridge/hassbridge unpair --all   # revoke (or by name or fingerprint prefix); immediate
/home/root/hassbridge/hassbridge fingerprint    # this TV's certificate fingerprint
/home/root/hassbridge/hassbridge version
```

Restart the service: `kill $(cat /tmp/hassbridge.pid); /var/lib/webosbrew/init.d/hassbridge`

Disable autostart without uninstalling: `touch /home/root/hassbridge/disabled`

## Configuration

`/home/root/hassbridge/config.json` is created on first start. Restart the service after editing it.

| Key                | Default            | Purpose                                                                 |
|--------------------|--------------------|-------------------------------------------------------------------------|
| `port`             | `9877`             | HTTPS port                                                              |
| `bind`             | `0.0.0.0`          | Set to the TV's LAN IP to avoid other interfaces                        |
| `allowShell`       | `false`            | Allows shell commands (`run_command` in Home Assistant)                 |
| `lunaAllow`        | `["*"]`            | Luna URIs that raw calls may use: exact URIs or prefixes ending in `*`. `[]` turns raw calls off |
| `allowFrom`        | `[]` (any)         | Source IPs or CIDRs allowed to connect, for example `["192.168.1.10"]`  |
| `toastAppId`       | `webosbrew`        | Source app ID for toasts                                                |
| `screenshotMethod` | `DISPLAY`          | `DISPLAY` or `SCREEN`                                                   |
| `storagePath`      | `/media/developer` | Filesystem reported as free storage                                     |
| `homebrewRepos`    | webosbrew's        | Homebrew repositories to check for app updates, in order of preference. HTTPS only. `[]` turns update checks off |

The built-in features (power, apps, inputs, volume, toasts, screenshots, reboot, Always Ready) don't go through `lunaAllow`, so you can lock raw calls down without losing anything:

```json
"lunaAllow": ["luna://com.webos.service.tvpower/*"]
```

## Security

### How pairing works

1. On first run the TV generates its own certificate (ECDSA P-256). The private key never leaves the TV. Home Assistant generates its own client certificate in the same way.
2. Home Assistant connects over TLS 1.3 and asks to pair. The TV makes a random 80-bit code and shows it only on screen, with the requester's IP, and in a root-only file for `hassbridge pair-code`.
3. You type the code into Home Assistant. Home Assistant does **not** send it. It sends an HMAC keyed by the code, covering both certificate fingerprints, both random challenges, the pairing ID and its name.
4. The TV works out the same HMAC from what it actually sees on the connection: its own certificate and the client certificate presented in this TLS handshake. If they match, it pins the client and answers with its own proof, which Home Assistant checks before pinning the TV.

After that, everything is mutual TLS 1.3 with both certificates pinned. The TV answers nothing but `/health` and pairing to unpaired clients.

### Threat model

| Threat                               | Result                                                                      |
|--------------------------------------|-----------------------------------------------------------------------------|
| Unpaired client on the LAN           | Refused (`401`). Plain HTTP and TLS 1.2 or older are refused too             |
| Passive sniffing                     | TLS 1.3 with forward secrecy. The code never appears on the wire            |
| Man in the middle during pairing     | Each side sees a different certificate, so both proofs fail                 |
| Guessing the code                    | 2⁸⁰ offline. Online: 3 tries per code, 3-minute expiry, 10 codes per 10 minutes |
| Fake TV                              | Can't produce the TV's proof without the code, so Home Assistant refuses it |
| TV reinstalled                       | New certificate: Home Assistant stops and asks you to pair again            |
| Compromised or leaked Home Assistant | It holds a paired key. Revoke it with `hassbridge unpair`, and limit what it can do with `allowShell`, `lunaAllow` and `allowFrom` |

The pairing protocol and certificate pinning are covered by end-to-end tests, including a decrypting proxy in the middle that checks the code never crosses the wire.

## Staying reachable while the TV is off

By default, pressing power suspends the TV to RAM. The service freezes with everything else, and only Wake-on-LAN reaches the TV.

With LG's *Always Ready* (`general.alwaysOn`) on, the power button parks the TV in **Active Standby** instead. The screen is off, but the system and network keep running, so the service stays reachable. Home Assistant has a switch for this, or you can call `POST /keep-awake`.

- The service never refuses the TV's suspend requests. Refusing them makes the TV cut power entirely and cold-boot.
- OLED panel maintenance still runs in Active Standby.
- Standby draw is around 12 W, against under 1 W when suspended.
- In *Settings → General → Always Ready*, choose the option without the background screen, so no static image sits on the OLED panel.
- webOS reboots itself after about 24 hours of uptime, at the next switch-off. The service comes back on its own after a couple of minutes.

## Waking into an app

`POST /launch` turns the TV on first if needed, waits until it reports it's on, then opens the app.

Some home screens reopen themselves a moment after the TV wakes, which can push the app you asked for into the background. LG's own home screen does this, and so do custom home screens such as Luma set with the Homebrew Channel's home chooser. After a wake, the service watches the foreground app for 6 seconds and opens your app again if it was displaced:

| `reclaim` | Reopens the app when focus goes to                                                                  |
|-----------|-----------------------------------------------------------------------------------------------------|
| `home`    | The home screen only (default): `com.webos.app.home`, or the app named in `/var/lib/webosbrew/homechooser/home` |
| `any`     | Any other app                                                                                       |
| `off`     | Never; the outcome is still reported                                                                |

The answer says whether the app opened, how many times it was reopened, and what has focus if it isn't the app.

## Remote buttons

webOS only accepts remote buttons from clients it has allowed through LG's second-screen service (the one LG's phone app and Home Assistant's built-in LG integration use). Calling the input service through luna as root isn't enough; it hands back a socket that only the second-screen service may use.

So `POST /key` does what those clients do, on the TV itself. It connects to the second-screen service on `127.0.0.1` (`wss` on 3001, falling back to `ws` on 3000), registers, opens the input socket and sends the buttons there. The input socket's address names the TV's LAN IP; the service always connects to `127.0.0.1` instead, so buttons never leave the TV.

The first time, the TV asks whether to allow remote control, and the service shows a toast saying so. Accept it with the remote. The TV's key is kept in `remote-key.json` and reused, so it doesn't ask again. If nobody accepts within 90 seconds, `/key` answers `409`.

Only LG's button names are accepted (`UP`, `DOWN`, `LEFT`, `RIGHT`, `ENTER`, `BACK`, `HOME`, `MENU`, `PLAY`, `PAUSE` and so on); anything else is refused with `400` before it reaches the TV. The registration message and button list follow [aiowebostv](https://github.com/home-assistant-libs/aiowebostv), the library behind Home Assistant's LG integration.

## Homebrew app updates

The Homebrew Channel only shows updates when you open it, so the service checks for you. Every six hours it reads the Homebrew repositories in `homebrewRepos` (webosbrew's by default) and compares them with the Homebrew apps installed on the TV. Home Assistant shows each app as an update with an Install button.

Installing doesn't use anything new. The service asks the Homebrew Channel's own install service to do it, passing the download address and SHA-256 from the repository. The Homebrew Channel downloads the package, refuses it if the hash doesn't match, and installs it, exactly as pressing Update in the Homebrew Channel does. That includes updating the Homebrew Channel itself, which it does in a way that keeps root.

It's deliberately narrow:

- **Updates only.** It only updates apps that are already on the TV, and only to the version a configured repository lists. It can't install anything new, even for a paired client.
- **HTTPS repositories only.** Packages without a valid SHA-256 or with a plain-HTTP download are ignored.
- **Not while you're using it.** The app that's open on the TV isn't replaced, and only one update installs at a time.

You trust a repository the same way the Homebrew Channel does: if it were compromised, the Channel would install the same package.

## Paths

| Path                                   | Purpose                                    |
|----------------------------------------|--------------------------------------------|
| `/home/root/hassbridge/hassbridge`     | Binary (replaced on update)                |
| `/home/root/hassbridge/config.json`    | Configuration (mode 0600)                  |
| `/home/root/hassbridge/server.key`     | The TV's private key (mode 0600)           |
| `/home/root/hassbridge/server.crt`     | The TV's certificate                       |
| `/home/root/hassbridge/clients.json`   | Paired clients                             |
| `/home/root/hassbridge/remote-key.json` | The TV's key for remote buttons (mode 0600). Delete it to be asked again |
| `/var/lib/webosbrew/init.d/hassbridge` | Boot hook run by the Homebrew Channel      |
| `/tmp/hassbridge.log`                  | Log (in RAM, trimmed automatically)        |
| `/tmp/hassbridge/pairing-code`         | The live pairing code, during pairing only |

## HTTP API

HTTPS only, TLS 1.3. Everything except `/health` and `/pair/*` needs a paired client certificate.

| Endpoint                                                          | Purpose                                                        |
|-------------------------------------------------------------------|----------------------------------------------------------------|
| `GET /health`                                                     | `{"ok":true,"version":…}`, no auth                             |
| `POST /pair/start` `{"client_name"}`                              | Shows a code on the TV, no auth                                |
| `POST /pair/finish` `{"pairing_id","client_name","client_nonce","client_mac"}` | Completes pairing, no auth                        |
| `GET /info`                                                       | Model, firmware, MACs, device ID, home apps, versions, whether remote buttons are allowed |
| `GET /state`                                                      | Power, foreground app, play state, audio, Always Ready, stats  |
| `GET /events`                                                     | Server-sent events with power, app and play state changes      |
| `GET /apps`                                                       | Visible apps, sorted by title                                  |
| `GET /inputs`                                                     | HDMI inputs                                                    |
| `POST /launch` `{"app_id","wake"?,"guard"?,"reclaim"?,"params"?}` | Opens an app, waking the TV first (see above)                  |
| `POST /power-on`                                                  | Wakes the screen from Active Standby or Screen Off             |
| `POST /power-off`                                                 | Standby. Never the full `shutDown`, which Wake-on-LAN can't undo |
| `POST /volume` `{"action":"up\|down\|mute\|set","mute"?,"level"?}` | Volume; answers with the new audio state                      |
| `POST /key` `{"keys":[…],"delay_ms"?}`                            | Presses up to 50 remote buttons in order (see above)           |
| `GET /homebrew` `?check=1`                                        | Installed Homebrew apps and available updates. `check=1` checks the repositories now |
| `POST /homebrew/update` `{"id"}`                                  | Updates an installed app through the Homebrew Channel. Progress shows in `/homebrew` and `/events` |
| `POST /media` `{"action":"play\|pause\|stop\|rewind\|fastForward"}` | webOS media controls for the app in front, same permission as `/key` |
| `POST /keep-awake` `{"enabled"}`                                  | Always Ready on or off                                         |
| `POST /toast` `{"message"}`                                       | On-screen toast                                                |
| `GET /screenshot?width=&height=&method=`                          | JPEG                                                           |
| `POST /reboot`                                                    | Reboots the TV                                                 |
| `POST /luna` `{"uri","payload","app_id"?,"timeout"?}`             | Raw luna call, limited by `lunaAllow`                          |
| `POST /exec` `{"command","timeout"?}`                             | Shell command, only with `allowShell`                          |

## Building

Requires Go 1.21 or later, standard library only.

```bash
make test       # vet and unit tests
make build      # dist/bin/hassbridge-linux-{arm,arm64,amd64}
make package    # dist/hassbridge-<version>.tar.gz, the release tarball
```

Pushing a `v*` tag builds and publishes a release with the tarball and `SHA256SUMS`.

The end-to-end tests run a real Home Assistant against this binary, with a simulated TV. They live in [ha-webos-bridge](https://github.com/synackray/ha-webos-bridge).

## Links

- Home Assistant integration: <https://github.com/synackray/ha-webos-bridge>
- webOS Homebrew project: <https://www.webosbrew.org>

## License

MIT, see [LICENSE](LICENSE).
