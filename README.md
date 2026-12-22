# matrix — a stoandl extension (Matrix on your wrist, with replies)

Surfaces your Matrix messages on the Pebble and lets you **reply from the watch** (canned replies). It
logs in as a **second device** on your own account, decrypts **end-to-end-encrypted** rooms, and sends
replies back through *your* account — so a reply genuinely comes from you.

It's a [stoandl](https://github.com/yoxcu/stoandl)
[extension](https://github.com/yoxcu/stoandl/blob/main/docs/extensions.md): a child process the daemon
spawns, speaking a small JSON-RPC-over-stdio protocol. The Matrix side is
[mautrix-go](https://github.com/mautrix/go) built with the pure-Go **goolm** crypto backend, so the
binary is fully static and **musl-clean** — it runs on postmarketOS / Plasma Mobile with no libc or
libolm dependency.

> This is a standalone repo, vendored into stoandl as a git submodule at `examples/extensions/matrix`.

## Why a separate extension (vs NeoChat's notifications)?

If NeoChat is running, its desktop notifications already mirror to the watch via stoandl's passive
bridge — but you can't *reply* to them (stoandl can't own the desktop notification bus). This extension
adds the missing half: it owns its own Matrix session, so wrist replies actually send. After installing,
**mute NeoChat's watch mirror** so you get one reply-capable notification instead of two (see
[Dedup](#dedup-with-neochat)).

## What works / what doesn't

- ✅ New messages → watch notification (sender, room, text; other files show a `📎` placeholder). Images:
  on a watch that shows pictures in notifications (Pebble Time 2 / Round 2, `notification.images` on in
  stoandl), the thumbnail is in the notification itself (_to be tested_); otherwise the notification has a
  **Preview** action that loads the picture into a bundled color/mono watchapp on demand.
- ✅ **Canned replies** from the wrist → sent via your account, as an `m.in_reply_to` reply.
- ✅ E2EE rooms (with the recovery-key bootstrap below) — current messages **and** history.
- ✅ Dismiss on the watch → marks the message read (clears it on NeoChat too).
- ✅ A message shown on the watch (its popup, or opened from the history) → marks it read, with
  `mark_read_on_view` (off by default; PebbleOS 4.40+ and stoandl's `notification.window_state`). A popup
  counts as soon as it appears: the watch can't tell whether anyone looks at it (_to be tested_).
- ✅ The watch's notification history (PebbleOS 4.39+) groups a group room's messages under the room's
  name, whoever sent them; a direct chat groups under the person, once the watch's Group by Sender
  (Settings → Notifications) is set to a range instead of its default Never (_to be tested_).
- ✅ Notifications carry the Element icon, a messaging one, so a Pebble Time 2 on PebbleOS 4.48+ lays them out
  as messages: a group room's name or a DM's person in the banner, the app name never the card's title
  (_to be tested_).
- ✅ Read it in NeoChat → it clears off the wrist.
- ⚠️ **No free-text replies** — the watch has no keyboard. You pick from a canned list. Voice dictation
  is offered (`allow_voice`) but only works once stoandl gains a real `TranscriptionProvider` (today a
  no-op), so treat replies as canned-only.

## Requirements

- **Go ≥ 1.25** and the **Pebble SDK** to build (only on the machine where you run `package.sh`; the
  watch/daemon host just runs the static binary and bundled PBW).
- A **Matrix account** and your homeserver URL.
- For encrypted rooms: **Secure Backup** set up in another client (NeoChat) + its **recovery key**
  (see [E2EE setup](#e2ee-setup)).

## Build & install

```sh
./package.sh                       # builds Matrix Preview PBW + static arm64/amd64 archives
# on the machine running stoandl, pick your arch:
stoandl ext install matrix-arm64.tar.gz    # phone (Plasma Mobile / pmOS)
# stoandl ext install matrix-amd64.tar.gz  # desktop
```

`ext install` extracts to `~/.config/stoandl/ext/matrix/` and enables it. The manifest declares
`"watchapps": ["matrix-preview.pbw"]`, so the daemon keeps that watchapp installed for you — it's
(re)installed on install/enable and on every watch connect (idempotently; bump the `.pbw` version to ship
an update), and removed on disable/uninstall. Because the manifest also declares `"requiresConfig": true`,
the daemon **won't start it until you configure it** — install reports
"needs configuration" (and posts a "matrix needs setup" *desktop* notification, which is bridged to your
watch automatically) instead of fail-looping. Configure it (below), then `stoandl ext restart matrix`.
If no watch was connected during install, sideload the PBW later with
`stoandl apps install ~/.config/stoandl/ext/matrix/matrix-preview.pbw`.

Manage it live: `stoandl ext list | disable matrix | enable matrix | restart matrix | uninstall matrix`.
(`uninstall` asks whether to keep your `config` — default yes, so a later reinstall restores your
settings; `--keep-config`/`--delete-config` skip the prompt.)

## Configuration

The only thing in the main `stoandl.conf` is `extensions.enabled = matrix`. Everything else lives in the
extension's own **`~/.config/stoandl/ext/matrix/config`** file (a `key = value` file, `#` comments, no
`extension.matrix.` prefix). The install ships a `config.example` to copy:

```sh
cd ~/.config/stoandl/ext/matrix
cp config.example config        # then edit `config` (it's preserved across reinstalls)
```

The stoandl app shows the main settings as a form (Apps → Extensions → matrix → Settings), and
`stoandl ext config matrix <key> <value>` sets one; both write this file, and the password, access token
and recovery key go to stoandl's secret store instead.

Secrets use a `<key>_file` form (e.g. `access_token_file`) that reads the value from a separate file —
preferred, since there's no sandbox. (A `extension.matrix.<key>` line in `stoandl.conf` still works as
an override if you ever need it, but the per-extension `config` file is the place.)

| key | required | default | meaning |
|-----|----------|---------|---------|
| `homeserver` | **yes** | — | homeserver base URL, e.g. `https://matrix.example.org` |
| `user_id` | **yes** | — | your full MXID, e.g. `@me:example.org` |
| `password` *(or `_file`)* | one of | — | account password — **recommended for E2EE**: mints a fresh device that can self-sign + receive keys |
| `access_token` *(or `_file`)* | one of | — | token for a **dedicated device that has never done E2EE** (a token from an existing Element/NeoChat session already has server keys → crypto init fails); must stay **stable** (rotating it requires wiping the store) |
| `recovery_key` *(or `_file`)* | for E2EE | — | your Secure-Backup recovery key (`EsT… ` base58) |
| `device_name` | no | `stoandl (Pebble)` | how this device appears in your Matrix device list |
| `notify` | no | `pushrules` | what buzzes the watch: `pushrules` / `mentions` / `all` |
| `canned_replies` | no | `OK,👍,On my way,Call you later,Talk later` | comma-separated reply menu |
| `allow_voice` | no | `true` | offer voice dictation (no-op until stoandl wires a transcriber) |
| `restore_history` | no | `true` | on first run, restore megolm key backup so history decrypts |
| `mark_read_on_dismiss` | no | `true` | dismissing on the watch sends a read receipt |
| `mark_read_on_view` | no | `false` | the message showing on the watch sends a read receipt, its popup as soon as it appears (the watch can't tell whether anyone looks); the message stays on the watch. Needs PebbleOS 4.40+ and stoandl's `notification.window_state` (*Tell stoandl what's on screen*), applied from the watch's next connection |
| `image_previews` | no | `true` | add a **Preview** action to image notifications (tap → load the picture into the bundled watchapp) |
| `transcribe_voice` | no | `true` | put the text of voice notes into their notification, through stoandl's speech-to-text (`voice.backend`; while that is off the notification goes out at once and nothing is downloaded). The notification waits for the text, 25 s at most, and is sent once; not at all when the room is read on another client meanwhile, or the extension stops |
| `image_preview_width` | no | `200` | preview bitmap width limit, clamped to `32..200` and the watch screen |
| `image_preview_height` | no | `228` | preview bitmap height limit, clamped to `32..228` and the watch screen |
| `image_preview_color_width` | no | `112` | color transfer width cap; larger previews render at 2x on the watch |
| `image_preview_color_height` | no | `128` | color transfer height cap; larger previews render at 2x on the watch |
| `image_preview_max_bytes` | no | `4194304` | largest thumbnail/full image fetched for preview |
| `image_preview_saturation` | no | `1.7` | OKLab chroma boost for color previews (`1.0` = off; ~1.5–1.9 vivid, hue-safe even on skin) |
| `store_path` | no | `$XDG_CONFIG_HOME/stoandl/matrix-ext` | crypto store + device identity (survives reinstall) |
| `log_level` | no | `info` | `debug` for full mautrix/protocol trace |

Minimal setup (encrypted rooms). In `~/.config/stoandl/stoandl.conf`:

```ini
extensions.enabled = matrix
```

In `~/.config/stoandl/ext/matrix/config`:

```ini
homeserver        = https://matrix.example.org
user_id           = @me:example.org
password_file     = ~/.config/stoandl/matrix.pass      # mints a fresh device (best for E2EE)
recovery_key_file = ~/.config/stoandl/matrix.recovery
```

> **Auth: prefer `password` for encrypted rooms.** A first password login mints a brand-new device with
> no server-side keys, which the recovery-key bootstrap can then self-sign and key-share into — clean.
> `access_token` only works if it's for a *fresh, dedicated* device: a token lifted from an existing
> Element/NeoChat session already has E2EE keys on the server, and crypto init will refuse it (the
> extension reports this with a clear message). Whichever you use, the device identity then persists in
> `store_path`, so the secret is only consulted at startup.

> **`notify = pushrules`** evaluates your account's *server-side push rules* — the same logic that
> decides whether NeoChat notifies you (DMs + @-mentions + your keywords). It's the single source of
> truth, so the watch buzzes for exactly what your phone would. Use `mentions` (DMs + @-mentions only)
> or `all` to override.

## E2EE setup

Your rooms are almost certainly encrypted, and a brand-new device starts with **no keys**. The reliable
fix is a one-time bootstrap from your recovery key:

1. In **NeoChat** (or Element): **Settings → Encryption** → ensure **Secure Backup** is on (this also
   sets up cross-signing + server-side key backup). Note the **recovery key**.
2. Give it to the extension via `recovery_key_file` (or `recovery_key`).
3. On startup the extension opens Secure Backup with that key, **self-signs its own device** (so your
   other clients trust it and share future message keys), and **restores the key backup** (so it can
   read history). After this, the device shows as **verified** in your device list.

Without a recovery key it can still run, but encrypted rooms won't decrypt until you verify the device
from another client, and history stays unreadable.

> The crypto store + device identity live under `store_path` (default `~/.config/stoandl/matrix-ext/`),
> **not** the extension dir — so `ext uninstall`/reinstall won't orphan your device or re-trigger the
> whole trust dance. Delete that dir to start fresh (then it re-bootstraps from the recovery key).

## Dedup with NeoChat

NeoChat's own desktop notifications also reach the watch (via stoandl's passive bridge). To avoid
double-buzzing, mute NeoChat's *watch mirror* — this extension's notifications use the app name `Matrix`,
which is unaffected:

```sh
stoandl notif mute neochat       # use the exact app name `stoandl notif styles` shows for NeoChat
```

(This mutes only the watch copy; NeoChat's desktop notifications are untouched.)

## How replies work

The watch has no keyboard, and the firmware only shows a notification's action menu **while it's the
live notification**. So: open the message on the wrist → **Select → Reply** → pick a canned line. The
watch optimistically shows **"Sent"** immediately; the extension then sends it through your account. If
the send actually fails, you get a follow-up "⚠ Reply failed" notification (the original "Sent" screen
can't be un-said — that's a deliberate seam in the protocol).

## Image previews

For `m.image` messages, the extension sends a normal notification with a **Preview** action. Nothing is
transferred until you tap it — then the bundled `Matrix Preview` watchapp is launched and that image is
loaded. Doing it on demand (rather than auto-launching on arrival) means back-to-back images no longer
race over the single preview app: each notification keeps its own image, and only one transfer ever runs
at a time. The watchapp reports its screen size and whether it supports color; the extension then fetches a small Matrix
thumbnail, decrypts encrypted thumbnail/file payloads when necessary, converts it to either Pebble
`GColor8` pixels or a 1-bit bitmap, and streams it over AppMessage. Both paths use **blue-noise
(void-and-cluster) dithering** for clean, grid-free output, and color previews get an **OKLab chroma
boost** (`image_preview_saturation`, default `1.7`) to counter the desaturation that quantising to the
watch's 64 colours causes — OKLab preserves hue, so it stays natural even on skin at high boost (set it
to `1.0` to disable). Color previews use a
smaller transfer size because they send one byte per pixel; when the final display area is larger, the
watchapp renders the received bitmap at 2x. Raise `image_preview_color_width` /
`image_preview_color_height` only if you prefer detail over speed. If the thumbnail is missing, too
large, unsupported, or slow to download, the watchapp shows a preview failure and the extension logs the
cause.

## Transport (long-poll now, UnifiedPush later)

v1 receives messages with a normal long-poll `/sync`. The client core is written behind a pluggable
`WakeSource`, so a future UnifiedPush wake (registering with your KUnifiedPush/ntfy distributor + a
Matrix pusher, then a one-shot sync per push) can drop in without touching the rest. For an always-on
daemon the battery difference is small unless the modem actually sleeps between pushes, so it's deferred.

## Files

| file | what |
|------|------|
| `matrix.go` | main — wires the extension protocol to the Matrix client |
| `client.go` | the Matrix session: login, crypto store, recovery bootstrap, sync, decrypt, reply |
| `media_preview.go` | Matrix media download/decryption, color/mono bitmap encoding, watchapp AppMessage transfer |
| `src/c/matrix_preview.c` | bundled Pebble watchapp that reports screen capabilities and renders incoming previews |
| `package.json` / `wscript` | Pebble SDK build metadata for `matrix-preview.pbw` |
| `stoandl_ext.go` | the Go protocol helper (stdio JSON-RPC framing + callbacks); also kept in stoandl's `examples/extensions/` as the canonical copy |
| `manifest.json` | `{ "name": "matrix", "cmd": "./stoandl-matrix" }` |
| `config.example` | template for the per-extension `config` file (copy to `config` and edit) |
| `package.sh` | builds the PBW and cross-builds the static `matrix-<arch>.tar.gz` archives |
| `db_smoke_test.go` | checks the pure-Go SQLite driver runs mautrix's schema migrations |

## Troubleshooting

- **Nothing on the watch** — check `notify` (try `all` to confirm the pipe works), and that NeoChat
  isn't the only thing muted. `log_level = debug` shows every received event + the push-rule decision.
- **"failed to decrypt"** — the recovery-key bootstrap didn't run (check the log for "cross-signing
  bootstrap complete") or Secure Backup is incomplete in NeoChat. New sessions also need a moment for
  key sharing right after first start.
- **`whoami failed`** — the `access_token` is wrong/expired, or it's not for the `user_id`/homeserver.
- All extension output goes to stoandl's log under the `[matrix]` tag.

## License

GPLv3, same as [stoandl](https://github.com/yoxcu/stoandl). See [LICENSE](LICENSE).
