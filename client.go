package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	_ "modernc.org/sqlite" // pure-Go SQLite driver (registers "sqlite") — keeps CGO_ENABLED=0

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/backup"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/crypto/ssss"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
	"maunium.net/go/mautrix/pushrules"
	"maunium.net/go/mautrix/sqlstatestore"
)

// notifyMode decides what surfaces to the watch.
const (
	notifyPushRules = "pushrules" // evaluate the account's server-side push rules (== what NeoChat notifies on)
	notifyMentions  = "mentions"  // DMs + @-mentions only
	notifyAll       = "all"       // every message in joined rooms
)

type config struct {
	homeserver              string
	userID                  id.UserID
	accessToken             string
	password                string
	deviceName              string
	recoveryKey             string
	storePath               string
	cannedReplies           []string
	allowVoice              bool
	notify                  string
	restoreHistory          bool
	markReadOnDismiss       bool
	markReadOnView          bool
	imagePreviews           bool
	transcribeVoice         bool
	imagePreviewWidth       int
	imagePreviewHeight      int
	imagePreviewColorWidth  int
	imagePreviewColorHeight int
	imagePreviewBytes       int64
	imagePreviewSaturation  float64
	logLevel                string
}

// parseConfig reads the extension.matrix.* settings injected via the initialize handshake. Secrets
// support a `<key>_file` indirection (read trimmed file contents) so they needn't sit in stoandl.conf.
func parseConfig(c map[string]string) (config, error) {
	var fileErrs []string
	get := func(key string) string {
		if v := strings.TrimSpace(c[key]); v != "" {
			return v
		}
		if path := strings.TrimSpace(c[key+"_file"]); path != "" {
			b, err := os.ReadFile(expand(path))
			if err != nil {
				fileErrs = append(fileErrs, fmt.Sprintf("%s_file (%s): %v", key, path, err))
				return ""
			}
			return strings.TrimSpace(string(b))
		}
		return ""
	}
	cfg := config{
		homeserver:              get("homeserver"),
		userID:                  id.UserID(get("user_id")),
		accessToken:             get("access_token"),
		password:                get("password"),
		deviceName:              or(get("device_name"), "stoandl (Pebble)"),
		recoveryKey:             get("recovery_key"),
		storePath:               or(expand(get("store_path")), defaultStorePath()),
		notify:                  or(strings.ToLower(get("notify")), notifyPushRules),
		restoreHistory:          boolOr(get("restore_history"), true),
		markReadOnDismiss:       boolOr(get("mark_read_on_dismiss"), true),
		markReadOnView:          boolOr(get("mark_read_on_view"), false),
		imagePreviews:           boolOr(get("image_previews"), true),
		transcribeVoice:         boolOr(get("transcribe_voice"), true),
		imagePreviewWidth:       intOr(get("image_preview_width"), 200, 32, 200),
		imagePreviewHeight:      intOr(get("image_preview_height"), 228, 32, 228),
		imagePreviewColorWidth:  intOr(get("image_preview_color_width"), 112, 32, 200),
		imagePreviewColorHeight: intOr(get("image_preview_color_height"), 128, 32, 228),
		imagePreviewBytes:       int64(intOr(get("image_preview_max_bytes"), 4*1024*1024, 256*1024, 20*1024*1024)),
		imagePreviewSaturation:  floatOr(get("image_preview_saturation"), 1.7, 0, 3),
		allowVoice:              boolOr(get("allow_voice"), true),
		logLevel:                or(strings.ToLower(get("log_level")), "info"),
	}
	replies := or(get("canned_replies"), "OK,👍,On my way,Call you later,Talk later")
	for _, r := range strings.Split(replies, ",") {
		if r = strings.TrimSpace(r); r != "" {
			cfg.cannedReplies = append(cfg.cannedReplies, r)
		}
	}
	if len(fileErrs) > 0 {
		return cfg, fmt.Errorf("couldn't read secret file(s): %s", strings.Join(fileErrs, "; "))
	}
	if cfg.homeserver == "" {
		return cfg, errors.New("extension.matrix.homeserver is required")
	}
	if cfg.userID == "" {
		return cfg, errors.New("extension.matrix.user_id is required (your full @user:server)")
	}
	if cfg.accessToken == "" && cfg.password == "" {
		return cfg, errors.New("extension.matrix needs an access_token (or access_token_file) or a password")
	}
	return cfg, nil
}

type target struct {
	room    id.RoomID
	event   id.EventID
	preview *event.MessageEventContent // non-nil for image messages w/ previews on — loaded on the "Preview" action
	viewed  bool                       // marked read because the watch showed it (mark_read_on_view)
}

// MatrixClient is the Matrix half of the extension: it owns the mautrix session, decrypts incoming
// messages, decides (via push rules) what to surface, and sends canned replies back via the account.
type MatrixClient struct {
	cfg config
	ext *Ext
	log zerolog.Logger
	ctx context.Context

	cli    *mautrix.Client
	helper *cryptohelper.CryptoHelper
	mach   *crypto.OlmMachine
	state  *sqlstatestore.SQLStateStore
	wake   WakeSource

	backupKey  *backup.MegolmBackupKey
	backupMu   sync.Mutex
	lastBackup time.Time // debounce on-decrypt-miss backup re-fetches

	rulesMu sync.RWMutex
	ruleset *pushrules.PushRuleset

	mentionRe *regexp.Regexp // word-boundary match of our localpart (mention fallback)

	mu        sync.Mutex
	items     map[string]target            // watch itemId -> message target
	roomItems map[id.RoomID][]string       // room -> active watch itemIds (to clear all on read-elsewhere)
	roomName  map[id.RoomID]string         // room -> display name (for the notification subtitle)
	held      map[id.RoomID][]*heldMessage // room -> messages whose notification waits for a text or picture
	wristRead map[id.EventID]bool          // events marked read because the watch showed them (mark_read_on_view)

	previewMu    sync.Mutex
	previewReady previewReadySignal
}

func NewMatrixClient(ctx context.Context, ext *Ext, cfg config) *MatrixClient {
	lvl, err := zerolog.ParseLevel(cfg.logLevel)
	if err != nil {
		lvl = zerolog.InfoLevel
	}
	logger := zerolog.New(zerolog.ConsoleWriter{
		Out:          os.Stderr,
		NoColor:      true,
		PartsExclude: []string{zerolog.TimestampFieldName},
	}).Level(lvl)
	return &MatrixClient{
		cfg:       cfg,
		ext:       ext,
		ctx:       ctx,
		log:       logger,
		wake:      longPollWake{}, // future: pick a UnifiedPush source when configured
		items:     map[string]target{},
		roomItems: map[id.RoomID][]string{},
		roomName:  map[id.RoomID]string{},
		held:      map[id.RoomID][]*heldMessage{},
		wristRead: map[id.EventID]bool{},
	}
}

// Start does the full bring-up (login, crypto store, recovery bootstrap, handlers) and launches the
// sync loop in a background goroutine. It returns once the session is live.
func (m *MatrixClient) Start() error {
	if err := os.MkdirAll(m.cfg.storePath, 0o700); err != nil {
		return fmt.Errorf("create store dir: %w", err)
	}
	pickleKey, err := loadOrCreatePickleKey(filepath.Join(m.cfg.storePath, "pickle.key"))
	if err != nil {
		return fmt.Errorf("pickle key: %w", err)
	}

	rawDB, err := sql.Open("sqlite", "file:"+filepath.Join(m.cfg.storePath, "crypto.db")+
		"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	// One shared crypto+state DB, single user: serialize writers so SQLite never returns "locked".
	rawDB.SetMaxOpenConns(1)
	rawDB.SetMaxIdleConns(1)
	db, err := dbutil.NewWithDB(rawDB, "sqlite3")
	if err != nil {
		return fmt.Errorf("wrap db: %w", err)
	}

	m.cli, err = mautrix.NewClient(m.cfg.homeserver, "", "")
	if err != nil {
		return fmt.Errorf("new client: %w", err)
	}
	m.cli.Log = m.log
	m.cli.Syncer = mautrix.NewDefaultSyncer()

	var loginAs *mautrix.ReqLogin
	if m.cfg.accessToken != "" {
		m.cli.AccessToken = m.cfg.accessToken
		m.cli.UserID = m.cfg.userID
		who, err := m.cli.Whoami(m.ctx)
		if err != nil {
			return fmt.Errorf("whoami failed (bad/expired access_token, or wrong homeserver URL %q?): %w",
				m.cli.HomeserverURL.String(), err)
		}
		m.cli.UserID = who.UserID
		m.cli.DeviceID = who.DeviceID
		m.log.Info().Str("user", who.UserID.String()).Str("device", who.DeviceID.String()).Msg("authenticated via access token")
	} else {
		loginAs = &mautrix.ReqLogin{
			Type:                     mautrix.AuthTypePassword,
			Identifier:               mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: m.cfg.userID.String()},
			Password:                 m.cfg.password,
			InitialDeviceDisplayName: m.cfg.deviceName,
		}
	}

	m.helper, err = cryptohelper.NewCryptoHelper(m.cli, pickleKey, db)
	if err != nil {
		return fmt.Errorf("crypto helper: %w", err)
	}
	m.helper.DBAccountID = m.cfg.userID.String()
	m.helper.LoginAs = loginAs
	m.helper.DecryptErrorCallback = func(evt *event.Event, err error) {
		algo, _ := evt.Content.Raw["algorithm"].(string)
		m.log.Warn().Err(err).
			Str("room", evt.RoomID.String()).Str("sender", evt.Sender.String()).Str("algorithm", algo).
			Msg("failed to decrypt event")
		// Only a genuinely missing megolm session can be recovered from server-side backup; an
		// unsupported algorithm or a too-early message index won't be fixed by re-downloading it.
		if errors.Is(err, crypto.ErrNoSessionFound) {
			go m.refetchBackupKeys()
		}
	}
	if err := m.helper.Init(m.ctx); err != nil {
		// Turn the two cryptohelper footguns into actionable messages.
		switch msg := err.Error(); {
		case strings.Contains(msg, "not marked as shared, but there are keys on the server"):
			return fmt.Errorf("crypto init failed: this access_token's device (%s) already has E2EE keys on the "+
				"server. Use a token for a fresh/dedicated device, or switch to password auth (mints a new device): %w",
				m.cli.DeviceID, err)
		case strings.Contains(msg, "mismatching device ID"):
			return fmt.Errorf("crypto init failed: the access_token's device (%s) differs from the one in the crypto "+
				"store (the token was rotated). Delete %s and restart to start fresh, or use a stable token: %w",
				m.cli.DeviceID, m.cfg.storePath, err)
		default:
			return fmt.Errorf("crypto init / login: %w", err)
		}
	}
	m.cli.Crypto = m.helper
	m.mach = m.helper.Machine()
	if ss, ok := m.cli.StateStore.(*sqlstatestore.SQLStateStore); ok {
		m.state = ss
	}
	m.log.Info().Str("user", m.cli.UserID.String()).Str("device", m.cli.DeviceID.String()).Msg("logged in")

	// Ensure our device keys + one-time keys are uploaded so other devices can share megolm sessions
	// to us. (Ongoing top-ups happen automatically during sync.)
	if err := m.mach.ShareKeys(m.ctx, 0); err != nil {
		m.log.Warn().Err(err).Msg("initial key upload failed")
	}

	if m.cfg.recoveryKey != "" {
		if err := m.bootstrapE2EE(); err != nil {
			m.log.Error().Err(err).Msg("E2EE recovery bootstrap failed — encrypted rooms may not decrypt")
		}
	} else {
		m.log.Warn().Msg("no recovery_key configured — this device must be verified from another client to read encrypted rooms")
	}

	if rs, err := m.cli.GetPushRules(m.ctx); err != nil {
		m.log.Warn().Err(err).Msg("couldn't fetch push rules; falling back to mention detection")
	} else {
		m.rulesMu.Lock()
		m.ruleset = rs
		m.rulesMu.Unlock()
	}

	// Word-boundary matcher for our localpart (mention fallback when push rules are unavailable).
	if lp := m.cli.UserID.Localpart(); len(lp) >= 3 {
		m.mentionRe = regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(lp) + `\b`)
	}

	syncer := m.cli.Syncer.(*mautrix.DefaultSyncer)
	syncer.OnEventType(event.EventMessage, m.onMessage)
	syncer.OnEventType(event.StateRoomName, m.onRoomName)
	syncer.OnEventType(event.AccountDataPushRules, m.onPushRulesChanged)
	syncer.OnEventType(event.EphemeralEventReceipt, m.onReceipt)

	// Build the blue-noise dither mask off the hot path so the first image preview isn't delayed.
	if m.cfg.imagePreviews {
		go func() { _ = blueNoiseThreshold(0, 0) }()
	}

	go m.syncForever()
	return nil
}

// syncForever runs the wake source (long-poll today), restarting on unexpected exit.
func (m *MatrixClient) syncForever() {
	for m.ctx.Err() == nil {
		err := m.wake.Run(m.ctx, m)
		if m.ctx.Err() != nil {
			return
		}
		m.log.Warn().Err(err).Msg("sync loop exited; retrying in 5s")
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// bootstrapE2EE opens 4S with the recovery key, self-signs this device (so other clients share future
// megolm sessions), and restores the megolm key backup (history) on first run.
func (m *MatrixClient) bootstrapE2EE() error {
	keyID, keyData, err := m.mach.SSSS.GetDefaultKeyData(m.ctx)
	if err != nil {
		return fmt.Errorf("get default SSSS key: %w", err)
	}
	key, err := keyData.VerifyRecoveryKey(keyID, m.cfg.recoveryKey)
	if errors.Is(err, ssss.ErrUnverifiableKey) {
		m.log.Warn().Msg("SSSS key has no MAC to verify against; proceeding with the provided key")
	} else if err != nil {
		return fmt.Errorf("verify recovery key (wrong key?): %w", err)
	}
	if err := m.mach.FetchCrossSigningKeysFromSSSS(m.ctx, key); err != nil {
		return fmt.Errorf("fetch cross-signing keys from SSSS: %w", err)
	}
	if err := m.mach.SignOwnDevice(m.ctx, m.mach.OwnIdentity()); err != nil {
		return fmt.Errorf("self-sign device: %w", err)
	}
	if err := m.mach.SignOwnMasterKey(m.ctx); err != nil {
		return fmt.Errorf("sign own master key: %w", err)
	}
	m.log.Info().Msg("cross-signing bootstrap complete — device is self-signed")

	bkBytes, err := m.mach.SSSS.GetDecryptedAccountData(m.ctx, event.AccountDataMegolmBackupKey, key)
	if err != nil {
		m.log.Warn().Err(err).Msg("no megolm backup key in 4S — history won't be restorable (new messages still work)")
		return nil
	}
	mbk, err := backup.MegolmBackupKeyFromBytes(bkBytes)
	if err != nil {
		return fmt.Errorf("parse megolm backup key: %w", err)
	}
	m.backupKey = mbk // kept for on-decrypt-miss re-fetch (refetchBackupKeys)

	// Pull the backup on every start (idempotent upsert by session id): catches sessions sent while we
	// were offline. mautrix never consults the backup on its own — only live to-device sharing — so this
	// (plus refetchBackupKeys on a miss) is what makes history + missed messages decryptable.
	if m.cfg.restoreHistory {
		if ver, err := m.mach.DownloadAndStoreLatestKeyBackup(m.ctx, mbk); err != nil {
			m.log.Warn().Err(err).Msg("megolm key-backup restore failed (will rely on live key sharing)")
		} else {
			m.log.Info().Str("version", string(ver)).Msg("restored megolm key backup (history decryptable)")
		}
	}
	return nil
}

// refetchBackupKeys re-downloads the megolm key backup after a decryption miss (debounced), so a session
// that didn't reach us live but is in server-side backup becomes decryptable for subsequent references.
func (m *MatrixClient) refetchBackupKeys() {
	if m.backupKey == nil {
		return
	}
	m.backupMu.Lock()
	if time.Since(m.lastBackup) < 30*time.Second {
		m.backupMu.Unlock()
		return
	}
	m.lastBackup = time.Now()
	m.backupMu.Unlock()
	if _, err := m.mach.DownloadAndStoreLatestKeyBackup(m.ctx, m.backupKey); err != nil {
		m.log.Warn().Err(err).Msg("on-demand key-backup fetch failed")
	} else {
		m.log.Debug().Msg("fetched key backup after a decryption miss")
	}
}

// ---- incoming -----------------------------------------------------------------------------------

func (m *MatrixClient) onMessage(ctx context.Context, evt *event.Event) {
	// May run on the sync goroutine OR a late-decrypt goroutine (cryptohelper re-dispatches once a key
	// arrives); all shared state below is guarded by m.mu.
	if evt.Sender == m.cli.UserID {
		return // our own message
	}
	// Skip the very first /sync of this run (its timeline is pre-existing history). Every restart
	// resumes from the persisted next_batch (non-empty since), so live messages AND offline catch-up
	// still come through — unlike a wall-clock filter, which would drop everything sent while we were down.
	if since, _ := ctx.Value(mautrix.SyncTokenContextKey).(string); since == "" {
		return
	}
	content := evt.Content.AsMessage() // non-nil even for empty/odd content
	if content.MsgType == "" && content.Body == "" {
		return // redaction race / relation-only event with nothing to show
	}
	if content.RelatesTo != nil && content.RelatesTo.Type == event.RelReplace {
		return // an edit — don't re-notify (the original already buzzed)
	}
	if !m.shouldNotify(ctx, evt) {
		return
	}
	sender := m.memberName(ctx, evt.RoomID, evt.Sender)
	room := m.roomDisplayName(evt.RoomID)
	subtitle := ""
	if room != "" && room != sender {
		subtitle = room
	}
	group := historySender(room, m.isDM(ctx, evt.RoomID))
	roomID, eventID := evt.RoomID, evt.ID
	body := summarize(content)
	// Image messages notify normally and (when previews are on) carry a "Preview" action that loads the
	// picture into the watchapp on demand — see OnAction. Lazy, not auto-launched: back-to-back images no
	// longer race over the single preview app, and only one transfer ever runs at a time.
	var actions [][2]string
	var preview *event.MessageEventContent
	if content.MsgType == event.MsgImage && m.cfg.imagePreviews {
		previewContent := *content
		if m.ext.NotificationImages.Load() {
			// The watch shows pictures in notifications itself (Time 2, Round 2): attach the thumbnail.
			// Off the sync loop; the download is bounded.
			ctx, stillWanted := m.hold(roomID)
			go func() {
				image := m.notificationImage(ctx, &previewContent)
				if !stillWanted() {
					return
				}
				m.sendMessageNotification(roomID, eventID, sender, subtitle, group, body, nil, nil, image)
			}()
			return
		}
		preview = &previewContent
		actions = [][2]string{{"preview", "Preview"}}
	}
	if content.MsgType == event.MsgAudio && content.MSC3245Voice != nil && m.cfg.transcribeVoice {
		// Held for its text and sent once: the watch keeps the first text of a notification it has, and a
		// second one under the same id only closes the popup. Off the sync loop, and awake meanwhile.
		voice := *content
		ctx, stillWanted := m.hold(roomID)
		go func() {
			defer m.ext.KeepAwake("voice note to text", voiceNoteTimeout)()
			if text := m.voiceNoteText(ctx, &voice, voiceNoteTimeout); text != "" {
				body = "🎤 " + text
			}
			if !stillWanted() {
				return
			}
			m.sendMessageNotification(roomID, eventID, sender, subtitle, group, body, nil, nil, "")
		}()
		return
	}
	m.sendMessageNotification(roomID, eventID, sender, subtitle, group, body, actions, preview, "")
}

// heldMessage is a message whose notification isn't sent yet. Guarded by MatrixClient.mu.
type heldMessage struct {
	cancel context.CancelFunc
	read   bool // the room was read on another client meanwhile
}

// hold registers a message of room whose notification waits for something. The context ends when the room is
// read elsewhere, which would have cleared the notification off the watch; stillWanted, called once right
// before sending, says whether to send it.
func (m *MatrixClient) hold(room id.RoomID) (ctx context.Context, stillWanted func() bool) {
	ctx, cancel := context.WithCancel(m.ctx)
	h := &heldMessage{cancel: cancel}
	m.mu.Lock()
	m.held[room] = append(m.held[room], h)
	m.mu.Unlock()
	return ctx, func() bool {
		cancel()
		m.mu.Lock()
		defer m.mu.Unlock()
		if h.read {
			return false
		}
		m.held[room] = slices.DeleteFunc(m.held[room], func(o *heldMessage) bool { return o == h })
		if len(m.held[room]) == 0 {
			delete(m.held, room)
		}
		return true
	}
}

func (m *MatrixClient) sendMessageNotification(
	roomID id.RoomID,
	eventID id.EventID,
	sender, subtitle, group, body string,
	actions [][2]string,
	preview *event.MessageEventContent,
	image string,
) {
	m.ext.Notify(Notification{
		Image:    image,
		AppName:  "Matrix",
		Title:    sender,
		Subtitle: subtitle,
		Sender:   group,
		Body:     body,
		// A messaging icon, so a watch that lays a message out as one (a Pebble Time 2 from PebbleOS 4.48:
		// the person in the banner, the app name never the card's title) does so for a DM, which names no
		// Sender, too.
		Icon:     "NotificationElement",
		ExtToken: string(roomID),
		Actions:  actions,
		// Per-MESSAGE id (not per-room) so each message is its own notification and alerts — keying on
		// the room collapsed every message onto one item that silently replaced the last. Stable on the
		// event id so a re-delivered event (sync replay / late decrypt) replaces rather than duplicates.
		ReplaceID:     string(eventID),
		CannedReplies: m.cfg.cannedReplies,
		AllowVoice:    m.cfg.allowVoice,
		OnItem: func(itemID string) {
			if itemID == "" {
				return
			}
			m.mu.Lock()
			m.items[itemID] = target{room: roomID, event: eventID, preview: preview}
			m.roomItems[roomID] = append(m.roomItems[roomID], itemID)
			m.mu.Unlock()
		},
	})
}

// historySender is what the watch's notification history groups a message by (PebbleOS 4.39+): a group
// room's name, so its members' messages share one group labelled with the room. A DM (or a room without
// a name) sends none, and the history groups by the title, the person.
func historySender(room string, dm bool) string {
	if dm {
		return ""
	}
	return room
}

func (m *MatrixClient) shouldNotify(ctx context.Context, evt *event.Event) bool {
	switch m.cfg.notify {
	case notifyAll:
		return true
	case notifyMentions:
		return m.isDM(ctx, evt.RoomID) || m.isMention(evt)
	default: // pushrules
		m.rulesMu.RLock()
		rs := m.ruleset
		m.rulesMu.RUnlock()
		if rs == nil {
			return m.isDM(ctx, evt.RoomID) || m.isMention(evt)
		}
		return rs.GetActions(&pushRoom{m: m, ctx: ctx, roomID: evt.RoomID}, evt).Should().Notify
	}
}

func (m *MatrixClient) isMention(evt *event.Event) bool {
	content := evt.Content.AsMessage()
	// Intentional mentions (m.mentions) are the authoritative signal.
	if content.Mentions != nil {
		for _, u := range content.Mentions.UserIDs {
			if u == m.cli.UserID {
				return true
			}
		}
	}
	// Fallback: the full MXID (specific enough) or our localpart as a *whole word* (avoids "al" in "also").
	body := content.Body + " " + content.FormattedBody
	if strings.Contains(strings.ToLower(body), strings.ToLower(m.cli.UserID.String())) {
		return true
	}
	return m.mentionRe != nil && m.mentionRe.MatchString(body)
}

func (m *MatrixClient) isDM(ctx context.Context, roomID id.RoomID) bool {
	if m.state == nil {
		return false
	}
	members, err := m.state.GetRoomMembers(ctx, roomID, event.MembershipJoin, event.MembershipInvite)
	return err == nil && len(members) <= 2
}

func (m *MatrixClient) onRoomName(ctx context.Context, evt *event.Event) {
	rn := evt.Content.AsRoomName()
	if rn == nil {
		return
	}
	name := strings.TrimSpace(rn.Name)
	if name == "" {
		return
	}
	m.mu.Lock()
	m.roomName[evt.RoomID] = name
	m.mu.Unlock()
}

func (m *MatrixClient) onPushRulesChanged(ctx context.Context, evt *event.Event) {
	if rs, err := pushrules.EventToPushRules(evt); err == nil && rs != nil {
		m.rulesMu.Lock()
		m.ruleset = rs
		m.rulesMu.Unlock()
		m.log.Info().Msg("push rules updated")
	}
}

func (m *MatrixClient) onReceipt(ctx context.Context, evt *event.Event) {
	rc := evt.Content.AsReceipt()
	if rc == nil {
		return
	}
	if !m.readElsewhere(*rc) {
		return
	}
	m.mu.Lock()
	itemIDs := m.roomItems[evt.RoomID]
	delete(m.roomItems, evt.RoomID)
	for _, iid := range itemIDs {
		delete(m.items, iid)
	}
	for _, h := range m.held[evt.RoomID] {
		h.read = true
		h.cancel()
	}
	delete(m.held, evt.RoomID)
	m.mu.Unlock()
	for _, iid := range itemIDs {
		m.ext.Close(iid) // read elsewhere (e.g. NeoChat) → clear it off the wrist
	}
}

// readElsewhere: the receipts include a read receipt of ours that another client (or this one, for a
// reply or a dismiss) sent. One sent because the watch showed the message (mark_read_on_view) doesn't
// count, once: clearing the room then would take the message off the screen it is being read on.
func (m *MatrixClient) readElsewhere(rc event.ReceiptEventContent) bool {
	read := false
	m.mu.Lock()
	defer m.mu.Unlock()
	for evtID, receipts := range rc {
		if _, ours := receipts[event.ReceiptTypeRead][m.cli.UserID]; !ours {
			continue
		}
		if m.wristRead[evtID] {
			delete(m.wristRead, evtID)
			continue
		}
		read = true
	}
	return read
}

// ---- outgoing (wrist actions) -------------------------------------------------------------------

// SendReply sends the chosen canned/dictated text to the room the notification came from, via this
// account. Runs async; surfaces a failure as a follow-up notification (the wrist already said "Sent").
func (m *MatrixClient) SendReply(itemID, text string) {
	m.mu.Lock()
	tgt, ok := m.items[itemID]
	m.mu.Unlock()
	if !ok {
		m.log.Warn().Str("item", itemID).Msg("reply for unknown notification (already cleared?)")
		return
	}
	go func() {
		content := &event.MessageEventContent{
			MsgType: event.MsgText,
			Body:    text,
			RelatesTo: &event.RelatesTo{
				InReplyTo: &event.InReplyTo{EventID: tgt.event},
			},
		}
		if _, err := m.cli.SendMessageEvent(m.ctx, tgt.room, event.EventMessage, content); err != nil {
			if errors.Is(err, context.Canceled) || m.ctx.Err() != nil {
				return // shutting down — don't fire a bogus "failed" into a closing pipe
			}
			m.log.Error().Err(err).Str("room", tgt.room.String()).Msg("reply send failed")
			m.ext.Notify(Notification{
				AppName: "Matrix", Title: "⚠ Reply failed", Body: trunc(text, 60),
				ExtToken: string(tgt.room),
			})
			return
		}
		m.log.Info().Str("room", tgt.room.String()).Msg("reply sent")
		// Replying clears the item, so our own read-receipt echo won't redundantly closeNotification it.
		m.mu.Lock()
		delete(m.items, itemID)
		m.roomItems[tgt.room] = removeString(m.roomItems[tgt.room], itemID)
		m.mu.Unlock()
		_ = m.cli.MarkRead(m.ctx, tgt.room, tgt.event)
	}()
}

// OnAction handles a wrist action-menu selection. Today the only action is "preview": load the image
// from that notification into the preview watchapp on demand. The transfer runs in the background — the
// extension protocol dispatches callbacks on its read goroutine, so blocking here would stall the bridge.
func (m *MatrixClient) OnAction(itemID, actionID string) {
	if actionID != "preview" {
		return
	}
	m.mu.Lock()
	tgt, ok := m.items[itemID]
	m.mu.Unlock()
	if !ok || tgt.preview == nil {
		m.log.Warn().Str("item", itemID).Msg("preview requested for unknown/expired notification")
		return
	}
	go m.openImagePreview(tgt.preview)
}

// Dismiss handles a wrist dismissal: mark the message read on the account (so it clears on NeoChat too).
func (m *MatrixClient) Dismiss(itemID string) {
	m.mu.Lock()
	tgt, ok := m.items[itemID]
	if ok {
		delete(m.items, itemID)
		m.roomItems[tgt.room] = removeString(m.roomItems[tgt.room], itemID)
	}
	m.mu.Unlock()
	if ok && m.cfg.markReadOnDismiss {
		go func() {
			if err := m.cli.MarkRead(m.ctx, tgt.room, tgt.event); err != nil {
				m.log.Warn().Err(err).Msg("mark read on dismiss failed")
			}
		}()
	}
}

// Viewed handles the watch showing a notification (the host's notification.window_state): with
// mark_read_on_view on, the message is marked read on the account, once. The item stays on the watch.
// A popup is reported as soon as it appears on arrival and the watch reports no button press, so
// "shown" is all anyone can know here: no dwell time would tell a glance from a watch lying on a desk,
// whose popup stays up until its timeout.
func (m *MatrixClient) Viewed(itemID string) {
	tgt, ok := m.claimView(itemID)
	if !ok {
		return
	}
	go func() {
		if err := m.cli.MarkRead(m.ctx, tgt.room, tgt.event); err != nil {
			m.mu.Lock()
			delete(m.wristRead, tgt.event)
			m.mu.Unlock()
			m.log.Warn().Err(err).Msg("mark read on view failed")
		}
	}()
}

// claimView: the message behind itemID is to be marked read now (mark_read_on_view on, a known item, not
// marked yet); its event is recorded so the receipt's echo doesn't clear it off the watch.
func (m *MatrixClient) claimView(itemID string) (target, bool) {
	if !m.cfg.markReadOnView {
		return target{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	tgt, ok := m.items[itemID]
	if !ok || tgt.viewed {
		return target{}, false
	}
	tgt.viewed = true
	m.items[itemID] = tgt
	m.wristRead[tgt.event] = true
	return tgt, true
}

// ---- helpers ------------------------------------------------------------------------------------

func (m *MatrixClient) memberName(ctx context.Context, roomID id.RoomID, user id.UserID) string {
	if m.state != nil {
		if member, err := m.state.GetMember(ctx, roomID, user); err == nil && member != nil && member.Displayname != "" {
			return member.Displayname
		}
	}
	return user.String()
}

func (m *MatrixClient) roomDisplayName(roomID id.RoomID) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.roomName[roomID]
}

// pushRoom adapts the state store to the pushrules.Room interface (member count + own display name).
type pushRoom struct {
	m      *MatrixClient
	ctx    context.Context
	roomID id.RoomID
}

func (r *pushRoom) GetMemberCount() int {
	if r.m.state == nil {
		return 2
	}
	members, err := r.m.state.GetRoomMembers(r.ctx, r.roomID, event.MembershipJoin)
	if err != nil {
		return 2
	}
	return len(members)
}

func (r *pushRoom) GetOwnDisplayname() string {
	return r.m.memberName(r.ctx, r.roomID, r.m.cli.UserID)
}

// WakeSource drives when the client syncs. Long-poll keeps /sync open continuously; a future
// UnifiedPush source would block on pushes and call a one-shot sync per push (same client core).
type WakeSource interface {
	Run(ctx context.Context, m *MatrixClient) error
}

type longPollWake struct{}

func (longPollWake) Run(ctx context.Context, m *MatrixClient) error {
	return m.cli.SyncWithContext(ctx)
}

func summarize(c *event.MessageEventContent) string {
	switch c.MsgType {
	case event.MsgEmote:
		return "* " + c.Body
	case event.MsgImage:
		return "📷 " + or(c.FileName, "Image")
	case event.MsgFile:
		return "📎 " + or(c.FileName, or(c.Body, "File"))
	case event.MsgVideo:
		return "🎬 " + or(c.FileName, "Video")
	case event.MsgAudio:
		return "🎤 " + or(c.FileName, "Audio")
	case event.MsgLocation:
		return "📍 " + or(c.Body, "Location")
	default:
		return or(c.Body, "(message)")
	}
}

func loadOrCreatePickleKey(path string) ([]byte, error) {
	if b, err := os.ReadFile(path); err == nil && len(b) >= 16 {
		return b, nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

func defaultStorePath() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(base, "stoandl", "matrix-ext")
}

func expand(p string) string {
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		return filepath.Join(os.Getenv("HOME"), strings.TrimPrefix(p, "~"))
	}
	return p
}

func or(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func boolOr(v string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	default:
		return fallback
	}
}

func intOr(v string, fallback, min, max int) int {
	i, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return fallback
	}
	if i < min {
		return min
	}
	if i > max {
		return max
	}
	return i
}

func floatOr(v string, fallback, min, max float64) float64 {
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return fallback
	}
	if f < min {
		return min
	}
	if f > max {
		return max
	}
	return f
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func removeString(s []string, v string) []string {
	out := make([]string, 0, len(s))
	for _, x := range s {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}
