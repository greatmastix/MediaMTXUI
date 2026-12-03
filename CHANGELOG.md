# Changelog

What changed in each release of MediaMTX UI, newest first. Each release's notes on GitHub are its section here.

To upgrade: run the [install script](docs/install-script.md) again, or download the release's `compose.yaml` (and
any add-on file you use, such as `compose.lan.yaml`), then `docker compose pull && docker compose up -d`. Details:
[Upgrading](docs/upgrading.md).

## [Unreleased]

## [1.5.0] - 2026-12-03

### New

- **Know when there is a new version.** Admins see a notice when a newer release is out, with links to what is new
  and how to update. **Skip this version** or **Remind me in 7 days** keeps it quiet, per admin; the dashboard still
  says it next to the version. The sidecar asks GitHub once a day; switch it off on the dashboard, or with
  `MTXUI_UPDATE_CHECK=off`. See [Upgrading](docs/upgrading.md#knowing-when-there-is-a-new-version).
- **Sign in with SSO (optional, off by default).** If you run an OpenID Connect identity provider (Pocket ID,
  Authentik, Keycloak, Dex…), an admin sets it up under **People → Single sign-on** (issuer URL and client ID of a
  public client; no secret; optionally the sign-in button's text, such as "Login with example.com").
  People link their own account on their **Account** page; from then on SSO is the only way they sign in and
  confirm admin-level changes, and their other sessions end. Roles stay in MediaMTX UI. Optionally, **automatic
  registration** creates an account on someone's first sign-in, with the role you choose (Streamer by default, never
  Admin); an existing account is never taken over, and a taken name gets a number. Admins unlink people; if the provider fails, `docker compose exec sidecar /mtxui sso disable`
  gives everyone their password back. Nothing changes until it is set up. See
  [People and access](docs/people.md#single-sign-on).

### Changed

- **MediaMTX 1.22.1** (with 1.22.0's and 1.21.4's fixes). Among them: SRT and MPEG-TS sources keep their timestamps and read AAC
  split across packets; RTSP sources in MPEG-TS demux mode reconnect after a drop again; WebRTC peers that fail to
  write are closed instead of hanging; failed holding-screen starts no longer leave work running.
- **MediaMTX 1.22 checks the config more strictly.** It refuses credentials in `fallback` and `sourceRedirect` URLs,
  upper-case schemes in forward destinations, and invalid values in `pathDefaults` even when no path uses them. The
  sidecar now checks `mediamtx.yml` at every start: if the file in place fails, admins see a warning with MediaMTX's
  reason, and the file is left as it is for them to fix (Config → Raw, or the config history).
- The event stream no longer carries the list of every viewer of every path: counts come from MediaMTX's new
  `readerCount`, and a path's page loads its readers when the count changes. Busy streams send far less.
- Go, web and test dependencies updated (chi 5.5, goose 3.30, SQLite 1.64, React 19.3.1, Vite 8.4, Playwright 1.65,
  among others).

### Security

- **Single sign-on** adds one outbound connection, to the provider an admin sets, checked like every other address
  the sidecar connects to (never the server itself, the stack's network or cloud metadata). Its callback URL carries
  the protocol's single-use code and state, which are bound to the browser that started the sign-in and to a key
  that never leaves the sidecar (PKCE). See [Security](docs/security.md#sign-in-and-sessions).
- go-jose 4.1.6, which checks the provider's sign-in tokens: an oversized RSA key in the provider's key set could tie
  up the sidecar's CPU (GHSA-mgcc-cww5-fp2q; keys are now capped at 4096 bits), and malformed tokens could crash it
  or slip through looser date and curve checks.
- **Go 1.27.4** for the sidecar, with security fixes in `net/http` among others, and golang.org/x/net v0.62.0 (with
  crypto, sys, sync and text).
- seroval 1.7.7 in the web app (two moderate advisories in 1.6.8; the app never serializes untrusted input with it).
- MediaMTX 1.22's security fixes: WebRTC audio packets arriving out of order or lost could crash MediaMTX (1.22.1);
  a crafted RTMP message could crash MediaMTX (unbounded nesting); RTSP over
  WebSocket could be made to buffer unbounded memory, and half-open connections were never closed; HLS and WebRTC
  could redirect to another site; the Control API now hides more secrets (SRT passphrases, bearer tokens,
  credentials inside URLs).
- **Post-quantum encryption for backups** (age 1.4.0, ML-KEM-768 with X25519). New installs get a post-quantum
  backup key. An existing install keeps backing up with its older X25519 key until an admin enters the backup
  passphrase once under **Backups → Post-quantum encryption**; older backups keep opening with their passphrase. See
  [Backups](docs/backups.md#post-quantum-encryption).

## [1.4.0] - 2026-10-25

### New

- **A stretch of a recording as the holding screen.** On a stream's recording, select up to an hour and press **Use
  as holding screen**: the browser transcodes it into the stream's format and puts it up. See
  [Holding screens](docs/holding-screens.md#a-stretch-of-a-recording).
- **Holding clips up to 3.9 GB and an hour long** (were 64 MB, and two minutes when transcoded in the browser), with
  upload progress. Set the size with `MTXUI_HOLDING_MAX_GB`. MediaMTX needs about 5 s more per hour of clip to load
  its configuration or start the stream.
- **Admins can set a password** for anyone on **People** (Edit, then Set password), including people invited but
  not joined yet. The usual password rules do not apply; it signs the person out everywhere and is audited. See
  [Setting a password](docs/people.md#setting-a-password).
- **Guest keys end to the second.** MediaMTX is told a guest key's expiry when the key is used and ends the
  connection itself at that moment; the sidecar's own check stays as a second line.

### Changed

- **MediaMTX 1.21.3.** Among its fixes: adding, removing or disabling one forward no longer restarts a stream's other
  forwards; recordings are deleted on time even when the configuration changes often; recordings keep their right
  length after packet loss; holding screens accept 7.1 AAC encoders.
- New installs name recording files with their time zone (`%z`, as MediaMTX does by default now). Existing installs
  keep their names, so their recordings stay listed; MediaMTX's new warning about it is harmless (see
  [Troubleshooting](docs/troubleshooting.md#harmless-warnings-in-mediamtxs-log)).
- Release notes come from this file: a release cannot be published without its section here.
- Storing an uploaded holding clip, and checking the clips at start, read the clip about 10 times faster (0.7 s
  instead of 7.6 s for an hour of video).
- **Backups leave out holding clips over 64 MB** (as before, but now they say so). A restore on a server without
  such a clip shows the offline screen on that stream instead of refusing the backup, and its preview names them.
- Behind a reverse proxy: allow request bodies up to 4 GB for holding clips (the examples in
  [Behind a proxy](docs/behind-a-proxy.md) do).

### Fixed

- A two-minute video transcoded into a 1080p holding clip could exceed the old 64 MB limit and was refused.
- Saving a new `logLevel` now warns that it restarts all of MediaMTX's servers (it always did, so encoders and
  viewers drop for a moment); the settings page said it interrupted nothing.

### Security

- **Keys stay out of the log viewer at debug level.** With `logLevel: debug`, MediaMTX 1.21.3 writes the stream key or
  guest key of every connection into its log file. The log viewer, its live view and the download hide them, and the
  settings page and the Logs page warn while debug is on. See [Logs](docs/logs-and-audit.md#mediamtxs-log-level-and-rotation).
- The four HTTP/2 advisories tolerated for MediaMTX 1.21.2's binary are fixed in 1.21.3.
- **Go 1.27.3** for the sidecar: Go's certificate checks distrust compromised intermediate certificates.
- zod 4.6.7 in the web app: validating an oversized list could exhaust the browser tab's memory. Vite, Vitest and the
  shadcn tool, used only to build and test, are updated past their advisories too.

## [1.3.0] - 2026-10-12

### New

- **See exactly what you export.** The recording page shows the **first and last frame** of the selection, with their
  times, so you see where an export begins and ends before you play or download it.
- **Handles on the selection.** Drag either end, or click a handle and use the arrow keys: a second per press, ten
  with Shift, a minute with Page Up and Page Down. A new **1 min** zoom places them to the second.
- **Streamers see their own streams' recordings**: they can play and download them; deleting stays with operators and
  admins.

### Security

- **MediaMTX 1.21.2.** Among its fixes: a crafted WebRTC watch request could crash MediaMTX; kicking RTSP sessions
  had a race; it is built with Go 1.27.2.
- **Go 1.27.2** for the sidecar: eleven fixes in Go's standard library, among them HTTP/2 crashes and memory
  exhaustion, unbounded Range headers and HTTP/1 desynchronisation.
- **Forwards may go to addresses on your local network** (another server or recorder next door). The server itself,
  its internal network and cloud metadata addresses stay refused.

### Fixed

- Playback on iPhone and Safari no longer stops after a while, and Tapo and TP-Link cameras record cleanly (MediaMTX
  1.21.2).

## [1.2.2] - 2026-10-04

### Fixed

- Install script: answering its yes/no question no longer ends it with an error.

## [1.2.1] - 2026-10-04

### Fixed

- Install script: run as `curl … | sudo bash`, it no longer stops silently after "Running"; it prints the address
  and the setup token.

### New

- Install script: checks memory, free memory, disk and CPU before installing, and offers a swap file on a small
  machine without one.

## [1.2.0] - 2026-10-03

### New

- **Install script**: one command from a fresh Linux machine to a running setup page, Docker included; run it again
  to upgrade. See [Install script](docs/install-script.md).

## [1.1.0] - 2026-10-03

The first public release: streams with their own pages and keys, live view and multi-view, recordings, forwarding,
holding screens, people and roles with second factors, configuration of MediaMTX with history, logs, audit log and
encrypted backups; HTTPS from Let's Encrypt built in, or a local network only.

[Unreleased]: https://github.com/greatmastix/MediaMTXUI/compare/v1.5.0...HEAD
[1.5.0]: https://github.com/greatmastix/MediaMTXUI/compare/v1.4.0...v1.5.0
[1.4.0]: https://github.com/greatmastix/MediaMTXUI/compare/v1.3.0...v1.4.0
[1.3.0]: https://github.com/greatmastix/MediaMTXUI/compare/v1.2.2...v1.3.0
[1.2.2]: https://github.com/greatmastix/MediaMTXUI/compare/v1.2.1...v1.2.2
[1.2.1]: https://github.com/greatmastix/MediaMTXUI/compare/v1.2.0...v1.2.1
[1.2.0]: https://github.com/greatmastix/MediaMTXUI/compare/v1.1.0...v1.2.0
[1.1.0]: https://github.com/greatmastix/MediaMTXUI/releases/tag/v1.1.0
