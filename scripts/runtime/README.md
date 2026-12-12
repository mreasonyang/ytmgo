# Native playback runtime

`prepare.py` builds the same runtime layout on macOS, Windows and Linux:
`ytmgo-playback-host[.exe]`, `ffmpeg[.exe]`, licenses and a content manifest.
There is no Node binary, npm installation, jsdom, Axios, or full YouTube.js SDK
in the app. The packager rejects stale legacy files and replaces the output
only after the new tree has passed checksum verification.

## Ownership

`internal/streaming` handles session bootstrap, selected-account authentication,
Innertube requests, proof configuration, format selection, URL transformation,
proof expiry, media leases, cancellation and bounded HTTPS range requests.
Account cookies remain in Go memory and are sent only to music.youtube.com.
Signed media URLs stay in Go; FFmpeg receives an opaque per-decoder loopback
capability through stdin. The former second HTTP relay is gone.

The native helper has three private JSON-line modes:

- `extract`: load only the pinned MIT YouTube.js extraction algorithms and ISC
  Meriyah parser; return extracted code and timestamp, then exit. A small plain
  AST clone adapter supplies Meriyah's host structuredClone requirement; the
  parser retains start/end offsets without redundant per-node range arrays.
- `eval`: QuickJS with a fresh realm per call, 32 MiB interpreter allocation
  bound and a three-second execution interrupt. No filesystem, network, process
  or Node module APIs are registered.
- `dom`: a hidden, nonpersistent Wry system WebView for MIT BgUtils. Go supplies
  the allowlisted interpreter and integrity response. Page scripts, images and
  subresources from YouTube HTML are not loaded. CSP disables network/media,
  audible APIs are disabled, and callbacks return through private IPC. A fixed
  local document keeps the required HTTPS origin: WebKit base URLs on macOS /
  Linux, and a dedicated temporary-folder host mapping on Windows. It does not
  load the remote page; subsequent navigation is denied.

These are resource/process boundaries, not a claim of an OS sandbox. The host
has fixed failure categories, bounded input/output and a watchdog. Graceful EOF
permits WebView cleanup; cancellation also has a bounded forced-termination
fallback. macOS explicitly selects a nonpersistent WKWebsiteDataStore, Windows
uses a private temporary WebView2 profile, and Linux uses incognito WebKitGTK.

Premium never creates the proof WebView. Same-account membership changes retain
current media leases but dispose of obsolete script/proof state. Identity
changes revoke every old lease. Expiry disposes of idle hosts. A maximum of four
leases and four active media requests covers current audio, next-track prefetch,
on-demand video and transitions. Audio ranges are 64 KiB, video ranges 512 KiB;
forwarding uses 32 KiB with backpressure and no whole-track cache.

Public protocol responses negotiate gzip with separate 16 MiB limits on wire
and expanded bytes. The complete proof HTML document gets a 60-second budget;
caller cancellation still wins. Media leases allow 20 seconds per upstream
read and recover a broken body at most twice per range, requesting only bytes
not already delivered. Native leases own these finite retry budgets, so FFmpeg
does not impose a competing loopback read timeout. Audio startup retains its
30-second first-PCM deadline, and seek/account changes/shutdown cancel stalled
work immediately. Compatibility relays retain a 90-second read watchdog.
Media ranges may follow at most three CDN redirects, validating every target
against the original HTTPS `*.googlevideo.com` media boundary and preserving
the requested bytes. Account/protocol redirects remain disabled; authentication
headers and media URLs are never forwarded to FFmpeg.

Video gives resolution (including cold proof initialization and resolver queue
wait) its own 90-second budget. Only after resolution completes does a separate
30-second first-frame deadline begin; it covers decoder opening and all initial
catch-up attempts together. Displaying the first frame stops that deadline.
Later playback stalls retain the existing 10-second bound. Video failures keep
safe upstream details or a fixed `video_resolution`, `video_first_frame`, or
`video_playback` stage so the failure phase is observable without raw logs.

## Build

Install Go, Rust/Cargo, Python 3 and native C build tools. Linux also requires
GTK 3/WebKitGTK 4.1 development packages. Windows FFmpeg builds under MSYS2
UCRT64 with gcc and make; WebView2 is the same prerequisite as the login helper.
The native application is cross-platform, but each platform's full bundle and
real playback require native-host acceptance.

`native/assets.lock.json` pins three public source archives by SHA-512. The
build-only Go esbuild module bundles about 150 KB of script assets into the
native executable. It does not run npm or package-install scripts. Cargo.lock
pins the Rust closure; FFmpeg 9.0.2 source is SHA-256 verified and built with the
existing limited codec/protocol configuration. License texts and build metadata
are copied into the runtime. QuickJS needs no V8/JIT signing entitlement.

Audio uses the `concatf` byte-stream protocol to pass its single private input
URL through stdin. The original media demuxer handles relative seeks, fragment
preroll, and nonzero container timestamp origins. A concat-demuxer `inpoint` can
expose preroll as a negative start time; outer `-ss 0` then incorrectly retains
that earlier audio while the UI clock starts at the requested position. Rebuild the bundled runtime
when updating this path, so its FFmpeg includes the `concatf` protocol.

```sh
python3 scripts/runtime/prepare.py
python3 scripts/runtime/prepare.py --verify
python3 -m unittest discover -s scripts/runtime -p 'test_*.py'
python3 scripts/runtime/run_tests.py
```

By default the last command runs offline native protocol/DOM fixtures and
streaming unit tests. To include the decoder acceptance tests used by the
three-platform Pikroo `playback` job, run the following after preparing the runtime.

```sh
python3 scripts/runtime/prepare_test_ffmpeg.py
python3 scripts/runtime/run_tests.py --player --count 1
```

The first command verifies the SHA-256 of a pinned imageio-ffmpeg 0.6.0
wheel and stages only its encoder in `build/test-tools`. Alternatively, skip
that command and set `YTMGO_FIXTURE_FFMPEG` to a local FFmpeg with the fixture
encoders. This tool creates synthetic media and stays out of the app bundle.
The tests decode with `build/runtime/ffmpeg`, use local files and loopback
HTTP fixtures, and leave the audio device closed. Every required decoder
test must pass on each repetition (1, 3 or 5). Linux runs the test command
under `xvfb-run -a dbus-run-session --`. [Runner setup](../../docs/PIKROO_CI.md)

Public anonymous initialization tests are separately opt-in through
`YTMGO_TEST_ANONYMOUS_WARM=1` and `YTMGO_TEST_NATIVE_HOST`. They exercise public
session/script/proof initialization only, never `/player`, media bytes or audio.
They do not establish real playback acceptance. Existing live playback tests
remain explicitly gated and must not run while the user has prohibited playback.

## Acceptance state

This migration is a candidate, not an installed or published release. See the
2026-10-31 entry in the root verification record for measured package sizes,
quiet checks, outstanding native-platform checks and deferred real playback /
whole-application memory measurements. Historical Node measurements must not be
reported as measurements of this implementation.
