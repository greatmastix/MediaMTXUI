# Security

What MediaMTX UI defends against, how, and the test or check that shows it. Every item below was reviewed for the
first public release; the evidence is a Go test (in `sidecar/`, run by `./dev test`), an end-to-end test (`e2e/`,
`./dev e2e`) or a `./dev` command. To report a vulnerability, see [SECURITY.md](../SECURITY.md).

**The setting.** The UI faces the internet, and so do the stream ports you open. The people it guards against are
anyone on the internet, and signed-in people who try to go beyond their role (a streamer reaching another stream, a
viewer changing settings). An admin can change everything by design; the host and Docker are trusted.

## Checklist

### Sign-in and sessions

- [x] **Passwords** are hashed with argon2id; a tampered or weakened hash is refused, and a hash made with weaker
  parameters is upgraded at the next sign-in.
  *Evidence:* `TestHashAndVerify`, `TestRejectsTamperedHashes` (internal/auth).
- [x] **Guessing is slow and does not reveal accounts.** Sign-ins are rate-limited per client address; five failures
  lock a username for 15 minutes from that client address (so nobody can lock you out everywhere), unknown usernames lock the same way, and an unknown username costs the same time
  as a wrong password. The lock table and the hasher's queue are bounded, so a flood of attempts cannot grow memory
  or queue CPU work; past the bound, sign-in answers "busy".
  *Evidence:* `TestLoginRateLimit`, `TestLoginTimingIsEqualised` (internal/app), `TestLockout`,
  `TestLockoutAttempts`, `TestLockoutBound`, `TestHasherBusy` (internal/auth), `TestLockoutIsolation`
  (internal/app).
- [x] **Sessions** are server-side, random, and end after 12 hours idle or 7 days in all (`MTXUI_SESSION_*`); signing
  out, a password change, a reset by an admin or a disabled account ends them.
  *Evidence:* `TestSessions`, `TestLoginLogout`, `TestJoinResetEndsSessions`, `TestPeopleEditing`.
- [x] **Second factors.** Authenticator codes (RFC 6238, one use each, counted against the lock) and recovery codes;
  passkeys need user verification (a PIN or biometric, not just a touch), work only over HTTPS, and are capped per
  person. Adding either needs the password again.
  *Evidence:* `TestTOTPVectors`, `TestTOTPSignIn`, `TestRecoveryCodes`, `TestPasskeys`,
  `TestPasskeyNeedsUserVerification`, `TestPasskeysNeedHTTPS`, `TestPasskeyCapAtStore`, `TestAccount`.
- [x] **"Confirm it's you"** before admin-level changes: people (unlinking someone's SSO included), the single
  sign-on settings, stream credentials, exposure control, the raw YAML editor, restoring a config snapshot, backups
  and restores, and switching the confirmation off. A confirmation lasts an hour. (Everyday settings are not on the
  list; see [By design](#by-design).)
  *Evidence:* `TestStepUp`, `TestStepUpRoutes` (the list itself is a test).
- [x] **Single sign-on (optional, off until an admin sets it up).** OpenID Connect as a public client: the
  authorization code flow with PKCE (S256) and a nonce, no client secret; the ID token's signature, issuer, audience,
  expiry and nonce are checked. Each sign-in is kept in memory for 10 minutes, bound to the browser by an `HttpOnly`
  cookie (a callback link sent to someone else does nothing) and, for linking and "Confirm it's you", to the session
  that started it, and used once; the code from the callback is worthless without the PKCE verifier, which never
  leaves the sidecar. The web app takes code and state out of the address bar and posts them to the API, so
  finishing is a same-origin, CSRF-checked, audited request. People link only their own account, after a successful
  round trip; an unknown identity is refused, unless an admin switched on automatic registration (off by default):
  then its first sign-in creates a new account with the role the admin chose (streamer, viewer or operator; admin is
  refused by the API and the database), linked to the identity's subject. It is named from the provider's
  `preferred_username` or email, made valid, with a number added if the name is taken: an existing account is never
  joined by name or email, and an identity linked under other settings gets no second account. Once linked, SSO is the only way that person
  signs in or confirms: password, passkey, authenticator app and reset codes are refused (said only after the right
  password), their other sessions end, and nothing is deleted. A link counts only while SSO is on with the issuer and
  client ID it was made with. `mtxui sso disable` (audited as `cli`) switches SSO off so stored credentials work
  again.
  *Evidence:* `TestSSOOffByDefault`, `TestSSOSettings`, `TestSSOLinkReplacesOtherLogins`, `TestSSOFlowBinding`,
  `TestSSODetachAndUnlink`, `TestSSOAutoCreate`, `TestSSOUsername` (internal/app), `TestRoundTrip`, `TestExchangeRefusals`, `TestCheckIssuer`,
  `TestGuardedFetches` (internal/sso), `TestSSO` (internal/cli), `TestMigrationToSSO`, `TestMigrationToSSOAutoCreate`, `TestCreateSSOUser` (internal/store), the e2e test
  "sign in with SSO" against Dex.
- [x] **First setup** needs a one-time token printed by `docker compose exec sidecar /mtxui setup-token`, and runs
  once, atomically. Invitations are one-time join codes.
  *Evidence:* `TestToken` (internal/setup), `TestSetupIsAtomicAndOnce`, `TestStreamsAndJoinCodes`, the e2e setup
  project.
- [x] **There is always an admin**: the last enabled admin cannot be demoted, disabled or deleted, even by two
  requests at once. An admin who lost the password with nobody to reset it gets a join code from
  `docker compose exec sidecar /mtxui reset-password --username NAME` (whoever can run that is root on the host);
  it is audited.
  *Evidence:* `TestChangeUserKeepsAnAdmin` (internal/store), `TestResetPassword` (internal/cli),
  `TestIssueJoinCodeResetsAPassword`.
- [x] **An admin may set a password that breaks the rules**, on purpose (a kiosk, a shared account). It needs "Confirm
  it's you", ends the person's sessions and unused codes, leaves their second factors in place, and is audited
  (`user.password.set`) with whether it met the rules; the password itself is never logged.
  *Evidence:* `TestAdminSetsPassword`, `TestStepUpRoutes`.
- [x] **Taking access away takes effect now.** Disabling, deleting, demoting or signing out someone (a password
  change and "sign out everywhere" included) closes their open live views within seconds; making a stream private or
  deleting it disconnects its anonymous viewers within about 2 s; what a guest key opened is disconnected when the
  key expires (by MediaMTX itself, which gets the expiry with the auth answer, and by the sidecar's sweep).
  *Evidence:* the `*_sessions_test.go` tests in internal/app, internal/mtxauth and internal/liveproxy,
  `TestGuestKeyExpiryWithMediaMTX`.
- [x] **Keys stay out of the log viewer.** At `logLevel: debug`, MediaMTX logs its auth requests with their body
  (stream keys, guest keys, viewer tickets, RTMP query credentials); the viewer, its live view and the download blank
  `password`, `token` and `query`, in either log format and in lines cut short. The file on disk keeps them, so the
  save bar and the Logs page warn while debug is on.
  *Evidence:* `TestRedact`, `TestRedactLeavesNoSecret`, `FuzzRedact`, `TestCopyRedacts`,
  `TestRedactsMediaMTXDebugLog` (the real MediaMTX, both formats), the e2e test "at debug level, the logs hide the
  credentials MediaMTX logs".

### Who may do what

- [x] **Every route has an access level** (public, streamer, viewer, operator, admin), and every non-public route
  refuses anonymous requests.
  *Evidence:* `TestRouteRegistry`, `TestRoles`, `TestRolesAndRouting`.
- [x] **Streamers see only their own streams**, in the API, the event stream and the recordings (play and download;
  deleting is for operators); MediaMTX's API is for viewers and up.
  *Evidence:* `TestStreamsAndStreamers`, `TestScopedSubscription`, `TestEventStreamsPerUser`,
  `TestStreamerSeesOwnRecordings`.
- [x] **MediaMTX asks the sidecar about every connection** (`authMethod: http`). Publishing needs the stream's key;
  watching needs a key, a guest key, a signed-in viewer's short-lived ticket, or a public stream (read only, never
  publish, never playback). The endpoint answers only MediaMTX.
  *Evidence:* `TestDecide`, `TestViewerTickets`, `TestGuestKeys`, `TestPublicStreams`, `TestInternalListener`.

### Requests from other sites

- [x] **CSRF.** Every state-changing request must come from the UI's own origin (`Sec-Fetch-Site`, then `Origin` or
  `Referer`) and carry the session's CSRF token; endpoints without a session demand a JSON body, which a form on
  another site cannot send.
  *Evidence:* `TestSameOrigin`, `TestValidCSRF` (internal/auth), `TestCSRFOnProxiedMutations`.
- [x] **The event stream and downloads** (recordings, backups, logs, the audit export) are GET requests that change
  nothing. The session cookie is `SameSite=Lax`, and every answer carries `Cross-Origin-Resource-Policy:
  same-origin` and no CORS headers, so another site can neither send the cookie with a background request nor read
  an answer. An event stream ends when its session does.
  *Evidence:* `TestSessionCookie`, `TestSecurityHeaders`, `TestEventStreamEndsWithTheSession`.
- [x] **Cookies and headers.** Over HTTPS the cookie is `__Host-` prefixed, `Secure`, `HttpOnly`; responses carry a
  strict Content-Security-Policy (no inline code, `frame-ancestors 'none'`), `X-Content-Type-Options`,
  `Referrer-Policy: same-origin`, `Cross-Origin-Opener-Policy`, a Permissions-Policy, and HSTS when the sidecar serves
  HTTPS itself. The e2e tests fail on any CSP violation.
  *Evidence:* `TestSessionCookie`, `TestSecurityHeaders`, `TestRunTLS`, every e2e test.

### Requests and proxies

- [x] **Client addresses** come from `X-Forwarded-For` only when the request comes from `MTXUI_TRUSTED_PROXIES`;
  rate limits and locks key on the real client.
  *Evidence:* `TestForwardedHostOnlyFromTrustedProxies`, `TestMiddleware`, `TestRateKey` (internal/auth/clientip).
- [x] **Request smuggling.** Ambiguous requests (two lengths, unknown or listed transfer codings, malformed or folded
  headers, two hosts) are refused; a chunked request ends its connection, so a proxy that framed it by
  `Content-Length` cannot slip a second request past it. Proxied requests to MediaMTX are rebuilt, not passed through.
  *Evidence:* `TestRequestFraming`, `TestUpstreamRequestIsRebuilt` (internal/proxy).
- [x] **SSRF.** Every address MediaMTX can be told to connect to (a path's `source`, a forward's destination) is
  checked: loopback, link-local (cloud metadata), the stack's own subnet and reserved ranges are refused everywhere;
  private LAN ranges are allowed, for pulled sources (cameras live there) and forwards (another server or recorder on
  the network). The single sign-on provider's address is checked the same way, private ranges allowed, and on
  every connection the sidecar makes to it (redirects included), with answers capped at 1 MiB; plain `http://` only
  for a provider on a private network. The MediaMTX
  API, HLS, WebRTC and playback proxies have fixed upstreams, and the API proxy allows only the operations of the
  vendored spec. There are no remote instances in this release.
  *Evidence:* `TestSources`, `TestForward`, `FuzzCheckURL` (internal/netguard), `TestTableCoversVendoredSpec`,
  `TestHLS`, `TestWHEP`, `TestExternal` (internal/liveproxy), `TestCheckIssuer`, `TestGuardedFetches` (internal/sso).
- [x] **Path traversal.** No request input reaches a filesystem call: recordings are deleted through MediaMTX's API,
  backups are opened through an `os.Root` confined to the backups directory, holding clips are named by the sidecar,
  path names are validated against MediaMTX's own rules.
  *Evidence:* `TestNoRequestInputInFilesystemCalls`, `FuzzRecordingPath` (internal/app), `TestValid`, `FuzzValid`
  (internal/pathname), `TestBackupRefused`.

### Limits (denial of service)

- [x] Request headers: 64 KiB, read within 10 s; request bodies must arrive within 30 s (uploads get longer); JSON
  bodies are size-capped and strict (unknown fields refused); MediaMTX's answers through the proxy: 32 MiB.
- [x] Bounded tables: sign-in locks (100,000 keys, swept), passkey ceremonies (10,000), single sign-on flows
  (10,000, 10 minutes each), viewer tickets and WebRTC
  sessions, live tails of the log viewer (32), event streams per person, guest keys (10 per stream), forwards (5),
  passkeys (10), saved layouts (50), multi-view tiles (9), config history (1,000 snapshots).
- [x] Expensive work is queued or capped: password hashing (at most 16 waiting), recording exports (concurrent
  exports and length), holding clips (3.9 GB by default, `MTXUI_HOLDING_MAX_GB`, an hour of video at most, and only
  with twice their size free on the disk; an upload that stalls for 2 minutes is cut off), backup uploads, the backup
  key's work factor.
- [x] Anonymous requests do not fill the audit log; audit fields are clipped.
  *Evidence:* `TestBodyDeadline`, `TestSlidingBodyDeadline`, `TestHoldingUploadLimits`, `TestHasherBusy`, `TestLockoutBound`, `TestRecordingExportCap`,
  `TestEventStreamsPerUser`, `TestSnapshotsPruned`, `TestWorkFactorCap`, `TestAuditAnonymous`, `TestPasskeyCapAtStore`.

### MediaMTX's configuration

- [x] **Nothing invalid or open reaches MediaMTX.** `mediamtx.yml` is written only by the sidecar, after validation:
  its own rules (authentication stays on, no anonymous publish or read, no listener conflicts, internal servers off
  the stream ports), then `mediamtx --validate-conf` with the pinned binary; then an atomic rename. Edits change only
  the lines they touch. If MediaMTX stops answering after a write, the previous file comes back.
  *Evidence:* `TestPipelineRejectsS4Cases`, `TestRules`, `TestEditAndReplace`, `TestWriterRestoresWhenMediaMTXStopsAnswering`,
  `FuzzEdits`, `TestRandomEdits` (internal/yamledit).
- [x] **The sidecar refuses to serve while MediaMTX's API answers anonymously** (an open default config).
  *Evidence:* `TestSafeMediaMTX`, `TestAnonymousAPIIsUnsafe` (internal/probe), `TestUnsafeGate`.

### Secrets

- [x] **Generated, not configured.** Secrets are created on the first start in the state volume (mode 600); none goes
  into `.env` or the compose file. Stream credentials are checked against an HMAC under a key in the state volume,
  so a copy of the database alone does not allow testing guesses; the keys a stream's page shows again, the
  authenticator secrets and the forward destinations (which carry other platforms' keys) are sealed with AES-256-GCM,
  each bound to its row. A forward's key never comes back to the browser.
  *Evidence:* `TestLoadKeyCreatesOncePrivately`, `TestSeal`, `TestCheck` (internal/credentials), `TestStreamForwards`.
- [x] **Not in URLs, not in logs.** Tokens travel in cookies and headers, never in URLs (a proxy's access log records
  URLs), except where the protocol puts them there: MediaMTX's HLS session id and a WHIP or WHEP session's URL
  ([SECURITY.md](../SECURITY.md)); MediaMTX's answers lose the credentials they carry (forward destinations, RTMP query strings) in the API
  proxy and the event stream, and the audit log records no secret. After
  every e2e run, `./dev e2e` searches the stack's logs for every secret the run used.
  *Evidence:* `TestRedaction` (internal/proxy), `TestQueryRedacted` (internal/live), `check_logged_secrets` in `dev`.
- [x] **No secret in the repository.** gitleaks reads every commit.
  *Evidence:* `./dev audit` ("no leaks found").

### Audit, backups, exposure control

- [x] **Every change is audited** (who, from where, when, what), the log is append-only, and the real client address
  is recorded behind a proxy.
  *Evidence:* `TestAuditIsAppendOnly` (internal/store), `TestAuditRecordsRealClients`, `TestAuditAnonymous`; the
  tests of mutating endpoints check their audit entries.
- [x] **Backups** are encrypted (age's post-quantum ML-KEM-768 + X25519 key, wrapped with scrypt under your
  passphrase; installs from 1.4 or earlier keep their X25519 key until the passphrase upgrades it, see
  [Backups](backups.md#post-quantum-encryption)); a damaged or
  hostile backup file is refused before anything is restored, and its `mediamtx.yml` passes the same checks as a
  config edit. A restore keeps the replaced server's audit log after the backup's; uploaded backup files are kept for
  a day (the newest three).
  *Evidence:* `TestBackupAndRestore`, `TestMaliciousPayloads`, `FuzzOpen`, `TestWorkFactorCap` (internal/backup).
- [x] **Exposure control** (optional) goes through a root helper that reads request files and applies only what a
  root-owned policy allows, never touches ufw rules of your own, and keeps a close-all from the host closed until the
  UI takes it in. Its automatic rules (on by default) open the stream ports to anyone while a stream is live, and are
  described in [docs/exposure-control.md](exposure-control.md).
  *Evidence:* `TestPolicyViolationsAreRefused`, `TestRequestFileIsReadSafely`, `TestOperatorRulesAreLeftAlone`,
  `TestHostCloseAllHolds`, `FuzzApply` (internal/portgate).

### Containers, dependencies, image

- [x] **Containers** run as uid 10002 on a read-only filesystem, with every capability dropped, `no-new-privileges`,
  memory and process limits, no Docker socket, no host network; MediaMTX's API, metrics, pprof, playback, HLS and
  WebRTC signalling ports are never published.
  *Evidence:* `scripts/compose-lint.mjs` (`./dev lint`), `scripts/compose-assert.sh hardening` and `ports-none`
  against the running e2e stack (`./dev e2e`).
- [x] **No known vulnerabilities.** govulncheck reads the sidecar's source (symbol level, with the toolchain and
  modules the image is built with) and MediaMTX's binary; npm audit allows no advisory for a dependency that reaches
  the browser bundle, and none critical for the build tools.
  The audit runs on every push and every week, so a new advisory shows up without a change here.
  *Evidence:* `./dev audit`. 2026-10-25: govulncheck finds no vulnerability the sidecar's code calls (Go 1.27.3,
  golang.org/x/net v0.61.0) and none in MediaMTX 1.21.3's binary; npm audit finds none at all.
- [x] **The image** is `FROM scratch`: the CA bundle, the sidecar's two binaries and MediaMTX's binary, nothing else
  to scan. It is built for amd64, arm64 and armv7 with provenance and an SBOM.
  *Evidence:* `Dockerfile`, `.github/workflows/release.yml`, `./dev audit`.
- [x] **Fuzzing** of the YAML editor, the validators and every parser of untrusted input: `FuzzEdits` (yamledit),
  `FuzzValid` (path names), `FuzzCheckURL` (netguard), `FuzzApply` (the exposure helper's request files), `FuzzOpen`
  (backup files), `FuzzRecordingPath`. Their seed corpora run with every `./dev test`.
  *Evidence:* `./dev fuzz [seconds]`.
- [x] **Upgrades** keep the data: the previous release's image creates people, streams, credentials, config history
  and audit entries, and this checkout's image opens them.
  *Evidence:* `./dev upgrade-test <ref>`.

## By design

Decisions, and limits we accept, so you can judge them for your setup.

- **New streams are public.** A public stream can be watched by anyone with its watch link: reading only, never
  publishing, never playback of recordings. The stream's owner or an operator can make it private on the stream's
  page; then viewers need a key, a guest key or a sign-in.
- **"Confirm it's you" covers admin-level actions only** (the list above). Everyday changes, such as the guided
  settings, a path's settings or stream settings, do not ask: each is validated before MediaMTX sees it and recorded
  in the audit log, and asking every time trains people to confirm without reading.
- **An open live view counts as activity.** A page that shows live data keeps its session from timing out while it
  is open (a wall display stays signed in); the maximum session age still ends it.
- **What MediaMTX does after the check is MediaMTX's.** A hostname that changes its address after it was checked
  (DNS rebinding), or an HTTP redirect or WHIP `Location` header that MediaMTX follows, can lead MediaMTX somewhere
  the check would refuse. Only admins set sources, stream owners set forwards, and everything inside
  the stack authenticates every request, so nothing there trusts a connection for its source address alone.
- **Forwards may go to the local network.** A stream's owner can forward it to any address MediaMTX can reach,
  private LAN addresses included (another server or a recorder next door), never to the server itself, the stack's
  own network or cloud metadata services. If your LAN holds services that must not receive a stream, give streamer
  accounts only to people you trust with that.
- **Single sign-on trusts the provider.** Whoever controls a linked identity at the provider controls that account
  here; protect the provider accordingly. With automatic registration on, the provider also decides who gets an
  account: everyone it lets sign in to this client does, so limit the client to a group there. Whether "Confirm it's you" with SSO asks for the passkey or password again
  is the provider's decision: the sidecar asks it to (`prompt=login`, `max_age=0`) and accepts a fresh round trip.
  The provider's callback URL carries the single-use code and the state, so a reverse proxy's access log records
  them (and the browser's next requests may carry them as `Referer`); they are useless by then, and without this
  browser's cookie and the sidecar's PKCE verifier.
- **The sidecar asks GitHub for new releases**, once a day (`api.github.com`, with the version as its user agent),
  unless an admin switches it off or `MTXUI_UPDATE_CHECK=off` is set. It shows admins only the version number and a
  link to the release's page on GitHub, both checked, nothing else from the answer.
- **Plain HTTP** (a `PUBLIC_URL` with `http://`, for a LAN) has no `Secure` cookie and no passkeys. Use HTTPS on
  anything reachable from the internet.
- **Stream protocols carry their own risks.** RTMP, RTSP and SRT without encryption send stream keys in clear; use
  RTMPS, RTSPS or SRT with a passphrase where that matters. MediaMTX's HLS session IDs appear in URLs; they are bound
  to the viewer's address.
- **Disconnecting after a restart.** Revoking or regenerating a key finds the sessions it opened, except sessions
  that started with a bearer token before the sidecar last restarted (MediaMTX lists them without a user). The
  stream page's Disconnect ends a publisher regardless.
- **The known limits in [SECURITY.md](../SECURITY.md#known-limits)**: "confirm it's you" accepts the password even
  with a second factor set up; MediaMTX's log shows a forward's URL without its credentials and fragment, but with
  a key written into its path; MediaMTX's plain log format lets a client add lines to it; the WHIP and WHEP endpoints
  send no CORS headers.
- **MediaMTX's debug log file holds keys.** At `logLevel: debug`, MediaMTX logs its auth requests with their body,
  stream keys and guest keys included, and only MediaMTX could leave them out. The sidecar hides them wherever it
  shows the log and warns while debug is on, but the file on the server keeps them until it rotates away.
