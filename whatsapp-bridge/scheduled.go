package main

// Scheduled messages (WhatsApp "conditional reveal", rolled out late 2026).
//
// A scheduled message reaches every recipient device right away, but sealed: the Signal
// payload is a waE2E.Message with only conditionalRevealMessage {encPayload, encIV,
// revealKeyID} set. The 32-byte reveal key stays on WhatsApp's server until the scheduled
// time, then arrives as a server notification:
//
//	<notification type="mex" from=...>
//	  <update op_name="NotificationScheduledMessageReveal">
//	    {"data":{"xwa2_notify_scheduled_message_reveal":{"rkid":..,"rk":<base64url>,"chat_jid":..,"st":..}}}
//	  </update>
//	</notification>
//
// encPayload is AES-256-GCM(key=rk, iv=encIV, no AAD) over a serialized waE2E.Message.
//
// The sender's own linked devices get the same sealed message with the key inline in the
// stanza (<meta type="scheduled_message" st=..><key rkid=..>32 bytes</key></meta>), and a
// "NotificationScheduledMessagePost" {rkid, status} when the server posts it. Until then
// the message has not been sent, so it must not show up in messages.db.
//
// Source: WhatsApp Web 2.3000.1059100485 (modules WAWebScheduledMsgCrypto,
// WAWebConditionalRevealPreProcessor, WAWebScheduledMsgRevealNotificationHandler,
// WAWebScheduledMsgPostNotificationHandler, WAWebHandleMsgParser), read on 15 Dec 2026.
//
// Upstream whatsmeow has the protobuf only: its mex handler drops every notification that
// is not a newsletter one, and message stanza children are not exposed. The bridge builds
// against the fork cristip73/whatsmeow (branch scheduled-messages, see go.mod), which adds
// events.ScheduledMessageReveal, events.ScheduledMessagePost, the stanza key in
// MsgMetaInfo and DecryptConditionalRevealMessage. Until 15 Dec 2026 the same data was read
// from the raw nodes whatsmeow hands to its "Recv" debug logger; that tap is still here,
// for diagnostics only (nodeTapLogger).
//
// Nothing is thrown away: the sealed payload is kept in scheduled_pending from the moment
// it arrives, so a message whose key is missed can still be opened later.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

const (
	scheduledMetaType     = "scheduled_message"
	scheduledRevealKeyLen = 32

	schedStatusPending     = "pending"     // sealed, waiting for the key (or for the post, if ours)
	schedStatusRevealed    = "revealed"    // opened and stored in messages
	schedStatusUnsupported = "unsupported" // opened, but the content is a type the bridge does not store
	schedStatusFailed      = "failed"      // key arrived, payload did not open (see error)
	schedStatusNotPosted   = "not_posted"  // our own scheduled message: the server reported a failure
	schedStatusCancelled   = "cancelled"   // unscheduled by the sender before the reveal
	schedStatusRevoked     = "revoked"     // deleted by the sender after the reveal
)

func (store *MessageStore) initScheduledTables() error {
	_, err := store.db.Exec(`
		CREATE TABLE IF NOT EXISTS scheduled_pending (
			msg_id TEXT NOT NULL,
			chat_jid TEXT NOT NULL,
			sender_jid TEXT NOT NULL,
			is_from_me BOOLEAN NOT NULL,
			received_at TIMESTAMP NOT NULL,
			reveal_key_id TEXT NOT NULL,
			enc_payload BLOB NOT NULL,
			enc_iv BLOB NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			revealed_at TIMESTAMP,
			error TEXT,
			PRIMARY KEY (msg_id, chat_jid)
		);
		CREATE INDEX IF NOT EXISTS idx_scheduled_pending_rkid ON scheduled_pending(reveal_key_id);

		CREATE TABLE IF NOT EXISTS scheduled_keys (
			reveal_key_id TEXT PRIMARY KEY,
			reveal_key BLOB,
			scheduled_ts INTEGER NOT NULL DEFAULT 0,
			released BOOLEAN NOT NULL DEFAULT 0,
			source TEXT,
			chat_jid TEXT,
			post_status TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS scheduled_edits (
			chat_jid TEXT NOT NULL,
			edit_id TEXT NOT NULL,
			target_msg_id TEXT NOT NULL,
			sender_jid TEXT NOT NULL,
			is_from_me BOOLEAN NOT NULL,
			received_at TIMESTAMP NOT NULL,
			message BLOB NOT NULL,
			PRIMARY KEY (chat_jid, edit_id)
		);
	`)
	return err
}

// scheduledHandler joins sealed messages with their reveal keys, in whichever order they arrive.
type scheduledHandler struct {
	store  *MessageStore
	logger waLog.Logger
	// process stores a revealed message the way a normal one is stored (processMessage);
	// it reports whether a row was written. Set by main before connecting.
	// A non-nil error means the database refused the write: the reveal is tried again.
	process func(*events.Message) (bool, error)

	mu          sync.Mutex // one reveal at a time
	work        chan func()
	nodesSeen   atomic.Int64
	otherMexOps sync.Map // op_name -> true, mex notifications already named in the log
	otherNotifs sync.Map // "type <child>..." -> true, other notifications already named
}

func newScheduledHandler(store *MessageStore, logger waLog.Logger) *scheduledHandler {
	h := &scheduledHandler{store: store, logger: logger, work: make(chan func(), 256)}
	go func() {
		for fn := range h.work {
			fn()
		}
	}()
	return h
}

func (h *scheduledHandler) enqueue(fn func()) {
	select {
	case h.work <- fn:
	default:
		go func() { h.work <- fn }()
	}
}

// ---------------------------------------------------------------------------------------------
// Keys and posts, from whatsmeow events (fork cristip73/whatsmeow, branch scheduled-messages)

// revealEvent handles the key the server releases at the scheduled time.
func (h *scheduledHandler) revealEvent(evt *events.ScheduledMessageReveal) {
	rkid := evt.RevealKeyID
	if rkid == "" || len(evt.RevealKey) != scheduledRevealKeyLen {
		h.logger.Warnf("[scheduled] reveal notification without a usable key (rkid=%q, key_len=%d)", rkid, len(evt.RevealKey))
		return
	}
	key := append([]byte(nil), evt.RevealKey...)
	st := normalizeUnixSeconds(unixOrZero(evt.ScheduledTime))
	chatJID := ""
	if !evt.Chat.IsEmpty() {
		chatJID = evt.Chat.String()
	}
	h.enqueue(func() {
		h.logger.Infof("[scheduled] reveal key received (rkid=%s, chat=%s, st=%d)", rkid, chatJID, st)
		h.keyArrived(rkid, key, st, chatJID, "reveal", true)
	})
}

// postEvent handles the sender-side notification about one of our own scheduled messages.
func (h *scheduledHandler) postEvent(evt *events.ScheduledMessagePost) {
	rkid, status, ts := evt.RevealKeyID, evt.Status, unixOrZero(evt.Mex.Timestamp)
	h.enqueue(func() {
		h.logger.Infof("[scheduled] post notification (rkid=%s, status=%s)", rkid, status)
		h.postArrived(rkid, status, ts)
	})
}

// ownKeyArrived records the reveal key our own scheduled message carries in its stanza
// (whatsmeow puts it in MsgMetaInfo). Not released: the message has not been posted yet.
// The key is written before the event handler returns, like the sealed payload: a stanza
// whatsmeow has handed over is not delivered a second time.
func (h *scheduledHandler) ownKeyArrived(info *types.MessageInfo) {
	rkid := info.MsgMetaInfo.ScheduledRevealKeyID
	if rkid == "" {
		return
	}
	key := normalizeRevealKey(info.MsgMetaInfo.ScheduledRevealKey)
	st := normalizeUnixSeconds(unixOrZero(info.MsgMetaInfo.ScheduledTime))
	h.logger.Infof("[scheduled] own scheduled message %s: key in stanza (rkid=%s, st=%d, key_len=%d)", info.ID, rkid, st, len(key))
	if h.storeKey(rkid, key, st, "", "meta", false) {
		h.enqueue(func() { h.tryReveal(rkid) })
	}
}
func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// normalizeRevealKey accepts the key as 32 raw bytes or 64 hex characters (both are
// accepted by WhatsApp Web's stanza parser). Anything else is returned empty.
func normalizeRevealKey(raw []byte) []byte {
	switch len(raw) {
	case scheduledRevealKeyLen:
		return append([]byte(nil), raw...)
	case scheduledRevealKeyLen * 2:
		if dec, err := hex.DecodeString(string(raw)); err == nil {
			return dec
		}
	}
	return nil
}

// ---------------------------------------------------------------------------------------------
// Raw node tap: diagnostics only
//
// Nothing here decides anything. The tap names the server notifications it sees and logs the
// shape (never the values) of scheduled-message stanzas, so a change on WhatsApp's side can
// be told apart from a bug of ours.

// nodeTapLogger wraps the logger given to whatsmeow.NewClient. whatsmeow logs every received
// stanza as recvLog.Debugf("%s", node), node being a *waBinary.Node (client.go, handleFrame).
type nodeTapLogger struct {
	waLog.Logger
	module string
	onNode func(*waBinary.Node)
}

func (l *nodeTapLogger) Debugf(msg string, args ...any) {
	if l.module == "Recv" && len(args) == 1 {
		if node, ok := args[0].(*waBinary.Node); ok && node != nil {
			l.onNode(node)
		}
	}
	l.Logger.Debugf(msg, args...)
}

func (l *nodeTapLogger) Sub(module string) waLog.Logger {
	return &nodeTapLogger{Logger: l.Logger.Sub(module), module: module, onNode: l.onNode}
}

// tap wraps the client logger so that received nodes pass through onNode.
func (h *scheduledHandler) tap(inner waLog.Logger) waLog.Logger {
	return &nodeTapLogger{Logger: inner, onNode: h.onNode}
}

// checkTap is called once connected: by then the <success> node (at least) went through the
// tap. Zero means whatsmeow changed how it logs received nodes; only the diagnostic lines
// are lost, keys arrive through events.
func (h *scheduledHandler) checkTap() {
	if h.nodesSeen.Load() == 0 {
		h.logger.Warnf("[scheduled] node tap saw no stanzas: the diagnostic lines about scheduled-message stanzas are off (whatsmeow changed its Recv logging?). Reveal keys are not affected, they arrive as events.")
	}
}

func attrText(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// onNode runs on whatsmeow's read loop: it only builds a short description and returns.
func (h *scheduledHandler) onNode(node *waBinary.Node) {
	h.nodesSeen.Add(1)
	switch node.Tag {
	case "notification":
		if attrText(node.Attrs["type"]) != "mex" {
			// Name each kind of server notification once per start (type and child tags,
			// never content): if WhatsApp moves the reveal key to another notification,
			// this line is how it gets found.
			kind := attrText(node.Attrs["type"])
			for _, child := range node.GetChildren() {
				kind += " <" + child.Tag + ">"
			}
			if _, seen := h.otherNotifs.LoadOrStore(kind, true); !seen {
				h.logger.Infof("server notification seen: type=%s (logged once per start)", kind)
			}
			return
		}
		for _, child := range node.GetChildren() {
			if child.Tag != "update" {
				continue
			}
			data, ok := child.Content.([]byte)
			if !ok {
				continue
			}
			op := attrText(child.Attrs["op_name"])
			if !strings.Contains(op, "Schedul") && !strings.Contains(string(data), "scheduled_message") {
				if _, seen := h.otherMexOps.LoadOrStore(op, true); !seen {
					h.logger.Infof("mex notification op_name=%s seen (not a scheduled-message one; logged once per start)", op)
				}
				continue
			}
			shape := mexShape(data)
			h.enqueue(func() { h.logger.Infof("[scheduled] raw mex %s: %s", op, shape) })
		}
	case "message":
		meta, ok := node.GetOptionalChildByTag("meta")
		if !ok || attrText(meta.Attrs["type"]) != scheduledMetaType {
			return
		}
		shape := "no <key>"
		if keyNode, ok := meta.GetOptionalChildByTag("key"); ok {
			raw, isBytes := keyNode.Content.([]byte)
			shape = fmt.Sprintf("<key> content_bytes=%d (bytes=%v), rkid_len=%d", len(raw), isBytes, len(attrText(keyNode.Attrs["rkid"])))
		}
		st := attrText(meta.Attrs["st"])
		h.enqueue(func() { h.logger.Infof("[scheduled] raw scheduled meta: %s, st_digits=%d", shape, len(st)) })
	}
}

// Names and JID servers the diagnostic line may print. Anything else is counted, not shown.
var (
	mexShapeNames   = map[string]bool{"xwa2_notify_scheduled_message_reveal": true, "xwa2_notify_scheduled_message_post": true}
	mexShapeFields  = map[string]bool{"rkid": true, "rk": true, "chat_jid": true, "st": true, "status": true}
	mexShapeServers = map[string]bool{
		types.GroupServer: true, types.HiddenUserServer: true, types.DefaultUserServer: true,
		types.NewsletterServer: true, types.BroadcastServer: true,
	}
)

// mexShape describes the JSON of a scheduled-message mex notification without any of its
// values: for each known field its JSON kind and length, plus what tells base64 variants
// apart. Unknown names are not printed either, only how many there are.
func mexShape(payload []byte) string {
	var p struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Sprintf("unparsable (%d bytes)", len(payload))
	}
	var parts []string
	unknownNames := 0
	for name, raw := range p.Data {
		if !mexShapeNames[name] {
			unknownNames++
			continue
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			parts = append(parts, name+"="+jsonValueShape("", raw))
			continue
		}
		var fs []string
		unknownFields := 0
		for field, value := range fields {
			if !mexShapeFields[field] {
				unknownFields++
				continue
			}
			fs = append(fs, field+"="+jsonValueShape(field, value))
		}
		sort.Strings(fs)
		if unknownFields > 0 {
			fs = append(fs, fmt.Sprintf("other_fields=%d", unknownFields))
		}
		parts = append(parts, name+"{"+strings.Join(fs, ", ")+"}")
	}
	sort.Strings(parts)
	if unknownNames > 0 {
		parts = append(parts, fmt.Sprintf("other_names=%d", unknownNames))
	}
	return strings.Join(parts, " ")
}

func jsonValueShape(field string, raw json.RawMessage) string {
	text := strings.TrimSpace(string(raw))
	switch {
	case text == "null":
		return "null"
	case text == "true" || text == "false":
		return "bool"
	case strings.HasPrefix(text, `"`):
		var v string
		if json.Unmarshal(raw, &v) != nil {
			return "string(?)"
		}
		out := fmt.Sprintf("string(len=%d)", len(v))
		switch field {
		case "rk":
			out += fmt.Sprintf("[padding=%v, url_chars=%v, std_chars=%v]",
				strings.HasSuffix(v, "="), strings.ContainsAny(v, "-_"), strings.ContainsAny(v, "+/"))
		case "st":
			_, err := strconv.ParseInt(v, 10, 64)
			out += fmt.Sprintf("[numeric=%v]", err == nil)
		case "chat_jid":
			server := "other"
			if i := strings.LastIndex(v, "@"); i >= 0 && mexShapeServers[v[i+1:]] {
				server = v[i+1:]
			}
			out += "[server=" + server + "]"
		}
		return out
	case strings.HasPrefix(text, "{"):
		return "object"
	case strings.HasPrefix(text, "["):
		return "array"
	default:
		return fmt.Sprintf("number(%d chars, integer=%v)", len(text), !strings.ContainsAny(text, ".eE"))
	}
}

// normalizeUnixSeconds turns a millisecond timestamp into seconds and drops nonsense.
func normalizeUnixSeconds(v int64) int64 {
	if v > 100_000_000_000 { // milliseconds
		v /= 1000
	}
	if v < 0 {
		return 0
	}
	return v
}

// ---------------------------------------------------------------------------------------------
// Sealed message arrives

// messageArrived stores a sealed scheduled message. It returns true when the event was one.
func (h *scheduledHandler) messageArrived(msg *events.Message) bool {
	crm := msg.Message.GetConditionalRevealMessage()
	if crm == nil {
		return false
	}
	chatJID := msg.Info.Chat.String()
	rkid := crm.GetRevealKeyID()
	// Our own scheduled message carries its key in the stanza.
	h.ownKeyArrived(&msg.Info)
	if len(crm.GetEncPayload()) == 0 || len(crm.GetEncIV()) == 0 || rkid == "" {
		h.logger.Warnf("[scheduled] sealed message %s in %s is missing fields (payload=%d, iv=%d, rkid=%q); not stored",
			msg.Info.ID, chatJID, len(crm.GetEncPayload()), len(crm.GetEncIV()), rkid)
		return true
	}
	res, err := h.store.db.Exec(
		`INSERT OR IGNORE INTO scheduled_pending
		(msg_id, chat_jid, sender_jid, is_from_me, received_at, reveal_key_id, enc_payload, enc_iv, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.Info.ID, chatJID, msg.Info.Sender.String(), msg.Info.IsFromMe, msg.Info.Timestamp,
		rkid, crm.GetEncPayload(), crm.GetEncIV(), schedStatusPending,
	)
	if err != nil {
		h.logger.Errorf("[scheduled] FAILED to keep sealed message %s in %s: %v", msg.Info.ID, chatJID, err)
		return true
	}
	if n, _ := res.RowsAffected(); n == 0 {
		h.logger.Infof("[scheduled] sealed message %s in %s already kept (redelivery)", msg.Info.ID, chatJID)
	} else {
		h.logger.Infof("[scheduled] sealed message %s in %s kept (from_me=%v, type=%s, rkid=%s, %d bytes); it shows up in messages when its key arrives",
			msg.Info.ID, chatJID, msg.Info.IsFromMe, crm.GetConditionalRevealMessageType(), rkid, len(crm.GetEncPayload()))
	}
	// The key may already be here (it came first, or this is our own message with the key inline).
	h.enqueue(func() { h.tryReveal(rkid) })
	return true
}

// historyMessageArrived keeps a sealed message found in a history sync, with its key when the
// phone included one (it does for our own pending scheduled messages).
func (h *scheduledHandler) historyMessageArrived(chatJID, msgID, senderJID string, isFromMe bool, ts time.Time,
	crm *waE2E.ConditionalRevealMessage, rkidFromMeta string, keyFromMeta []byte, scheduledTS int64) {
	rkid := crm.GetRevealKeyID()
	if msgID == "" || rkid == "" || len(crm.GetEncPayload()) == 0 || len(crm.GetEncIV()) == 0 {
		return
	}
	if _, err := h.store.db.Exec(
		`INSERT OR IGNORE INTO scheduled_pending
		(msg_id, chat_jid, sender_jid, is_from_me, received_at, reveal_key_id, enc_payload, enc_iv, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msgID, chatJID, senderJID, isFromMe, ts, rkid, crm.GetEncPayload(), crm.GetEncIV(), schedStatusPending,
	); err != nil {
		h.logger.Errorf("[scheduled] FAILED to keep sealed history message %s in %s: %v", msgID, chatJID, err)
		return
	}
	h.logger.Infof("[scheduled] sealed history message %s in %s kept (from_me=%v, rkid=%s)", msgID, chatJID, isFromMe, rkid)
	if key := normalizeRevealKey(keyFromMeta); key != nil && rkidFromMeta == rkid {
		// Ours: wait for the post. Someone else's with a key: the phone already opened it.
		h.enqueue(func() { h.keyArrived(rkid, key, normalizeUnixSeconds(scheduledTS), chatJID, "history", !isFromMe) })
	} else {
		h.enqueue(func() { h.tryReveal(rkid) })
	}
}

// historyOwnPending holds one of our own scheduled messages that a history sync delivered in
// clear before the server posted it. It is sealed with its own reveal key, exactly as it
// would have arrived live, so the post notification opens it like any other. Returns false
// when the metadata is incomplete (the caller then stores the message as usual). There is no
// age cutoff, as in WhatsApp Web: metadata on a message means it is still scheduled, and a
// message whose time passed without a post (failed, cancelled) must not show up as sent.
func (h *scheduledHandler) historyOwnPending(chatJID, msgID, ownJID string, inner *waProto.Message,
	rkid string, rawKey []byte, scheduledTS int64) bool {
	key := normalizeRevealKey(rawKey)
	scheduledTS = normalizeUnixSeconds(scheduledTS)
	if inner == nil || msgID == "" || rkid == "" || key == nil || scheduledTS == 0 {
		return false
	}
	plain, err := proto.Marshal(inner)
	if err != nil {
		h.logger.Warnf("[scheduled] own pending history message %s in %s: %v", msgID, chatJID, err)
		return false
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return false
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return false
	}
	iv := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(iv); err != nil {
		return false
	}
	if _, err := h.store.db.Exec(
		`INSERT OR IGNORE INTO scheduled_pending
		(msg_id, chat_jid, sender_jid, is_from_me, received_at, reveal_key_id, enc_payload, enc_iv, status)
		VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?)`,
		msgID, chatJID, ownJID, time.Now(), rkid, gcm.Seal(nil, iv, plain, nil), iv, schedStatusPending,
	); err != nil {
		h.logger.Errorf("[scheduled] FAILED to hold own pending history message %s in %s: %v", msgID, chatJID, err)
		return false // better stored early than lost
	}
	h.logger.Infof("[scheduled] own scheduled message %s in %s from history held until it is posted (rkid=%s, st=%d)", msgID, chatJID, rkid, scheduledTS)
	h.enqueue(func() { h.keyArrived(rkid, key, scheduledTS, chatJID, "history", false) })
	return true
}

// cancelled handles a scheduled message being taken back: MESSAGE_UNSCHEDULE (checkSender:
// only the sender of the sealed message may unschedule it) or a plain revoke naming it (no
// check, the same policy as revokes of stored messages). It runs after everything already
// queued and waits for a reveal in progress: a message revealed in the meantime is removed
// again, and one not revealed yet never will be.
func (h *scheduledHandler) cancelled(msgID, chatJID, bySenderJID string, byMe, checkSender bool) {
	// Most revokes name ordinary messages: nothing to wait for. A sealed message has its
	// row from the moment its event was handled, so the row is there if it is one.
	var one int
	if h.store.db.QueryRow(
		`SELECT 1 FROM scheduled_pending WHERE msg_id = ? AND chat_jid = ?`, msgID, chatJID,
	).Scan(&one) != nil {
		return
	}
	h.drain()
	h.mu.Lock()
	defer h.mu.Unlock()

	var senderJID, status string
	var isFromMe bool
	err := h.store.db.QueryRow(
		`SELECT sender_jid, is_from_me, status FROM scheduled_pending WHERE msg_id = ? AND chat_jid = ?`, msgID, chatJID,
	).Scan(&senderJID, &isFromMe, &status)
	if err == sql.ErrNoRows {
		return
	}
	if err != nil {
		h.logger.Warnf("[scheduled] cannot read %s in %s for cancellation: %v", msgID, chatJID, err)
		return
	}
	if checkSender && (isFromMe != byMe || (!isFromMe && !h.store.sameUser(senderJID, bySenderJID))) {
		h.logger.Warnf("[scheduled] ignored cancellation of %s in %s: not from the sender of the scheduled message", msgID, chatJID)
		return
	}
	newStatus := schedStatusCancelled
	switch status {
	case schedStatusPending, schedStatusFailed, schedStatusNotPosted:
	case schedStatusRevealed, schedStatusUnsupported:
		newStatus = schedStatusRevoked
	default:
		return
	}
	// Remove the stored copy whatever the status says: a reveal may have written the message
	// and then failed (or crashed) before recording it, leaving the row pending.
	if err := h.store.DeleteMessageByID(msgID, chatJID); err != nil {
		h.logger.Warnf("[scheduled] cannot remove taken-back scheduled message %s in %s: %v", msgID, chatJID, err)
		return
	}
	if _, err := h.store.db.Exec(
		`UPDATE scheduled_pending SET status = ? WHERE msg_id = ? AND chat_jid = ?`, newStatus, msgID, chatJID,
	); err != nil {
		h.logger.Warnf("[scheduled] cannot mark %s in %s %s: %v", msgID, chatJID, newStatus, err)
		return
	}
	_, _ = h.store.db.Exec(`DELETE FROM scheduled_edits WHERE target_msg_id = ? AND chat_jid = ?`, msgID, chatJID)
	h.logger.Infof("[scheduled] scheduled message %s in %s taken back by its sender (%s)", msgID, chatJID, newStatus)
}

// drain returns when the work queued so far (keys, posts, reveals) has run, or after a
// timeout. Called from whatsmeow's event handler, never from the worker itself.
func (h *scheduledHandler) drain() {
	done := make(chan struct{})
	h.enqueue(func() { close(done) })
	select {
	case <-done:
	case <-time.After(90 * time.Second):
		h.logger.Warnf("[scheduled] reveal queue still busy after 90 s; going on without waiting")
	}
}

// waitForReveal returns once no reveal of msgID is queued or in progress, if msgID is a
// scheduled message.
func (h *scheduledHandler) waitForReveal(msgID, chatJID string) {
	var one int
	if msgID == "" || h.store.db.QueryRow(
		`SELECT 1 FROM scheduled_pending WHERE msg_id = ? AND chat_jid = ?`, msgID, chatJID,
	).Scan(&one) != nil {
		return
	}
	h.drain()
	h.mu.Lock()
	h.mu.Unlock() //nolint:staticcheck // waiting is the point
}

// holdEdit keeps an edit whose target is a scheduled message not revealed yet: there is no
// row to edit, and the reveal would store the text from before the edit. The edit is applied
// right after the reveal (applyHeldEdits). Returns true when the edit was kept. Call it
// after waitForReveal.
func (h *scheduledHandler) holdEdit(msg *events.Message) bool {
	targetID := msg.Message.GetProtocolMessage().GetKey().GetID()
	chatJID := msg.Info.Chat.String()
	var one int
	if targetID == "" || h.store.db.QueryRow(
		`SELECT 1 FROM scheduled_pending WHERE msg_id = ? AND chat_jid = ?`, targetID, chatJID,
	).Scan(&one) != nil {
		return false // not a scheduled message: nothing to wait for
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var status string
	if h.store.db.QueryRow(
		`SELECT status FROM scheduled_pending WHERE msg_id = ? AND chat_jid = ?`, targetID, chatJID,
	).Scan(&status) != nil || status != schedStatusPending {
		return false
	}
	raw, err := proto.Marshal(msg.Message)
	if err != nil {
		h.logger.Warnf("[scheduled] cannot keep edit %s of sealed message %s in %s: %v", msg.Info.ID, targetID, chatJID, err)
		return false
	}
	if _, err := h.store.db.Exec(
		`INSERT OR IGNORE INTO scheduled_edits (chat_jid, edit_id, target_msg_id, sender_jid, is_from_me, received_at, message)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		chatJID, msg.Info.ID, targetID, msg.Info.Sender.String(), msg.Info.IsFromMe, msg.Info.Timestamp, raw,
	); err != nil {
		h.logger.Errorf("[scheduled] FAILED to keep edit %s of sealed message %s in %s: %v", msg.Info.ID, targetID, chatJID, err)
		return false
	}
	h.logger.Infof("[scheduled] edit %s of sealed message %s in %s kept; applied when the message is revealed", msg.Info.ID, targetID, chatJID)
	return true
}

// applyHeldEdits runs the edits kept by holdEdit through the normal message processing,
// oldest first. Called with h.mu held, once msgID is stored and marked revealed. An edit the
// database refused stays in scheduled_edits and is tried again on the next connect
// (retryHeldEdits); anything else (applied, or refused for good: wrong sender, older than
// the edit already applied) is removed.
func (h *scheduledHandler) applyHeldEdits(msgID, chatJID string) {
	rows, err := h.store.db.Query(
		`SELECT edit_id, sender_jid, is_from_me, received_at, message FROM scheduled_edits
		WHERE target_msg_id = ? AND chat_jid = ? ORDER BY received_at, rowid`, msgID, chatJID,
	)
	if err != nil {
		h.logger.Warnf("[scheduled] cannot read kept edits of %s in %s: %v", msgID, chatJID, err)
		return
	}
	type heldEdit struct {
		id, senderJID string
		isFromMe      bool
		ts            time.Time
		raw           []byte
	}
	var edits []heldEdit
	for rows.Next() {
		var e heldEdit
		if rows.Scan(&e.id, &e.senderJID, &e.isFromMe, &e.ts, &e.raw) == nil {
			edits = append(edits, e)
		}
	}
	rows.Close()
	chat, chatErr := types.ParseJID(chatJID)
	for _, e := range edits {
		var inner waProto.Message
		sender, senderErr := types.ParseJID(e.senderJID)
		if err := proto.Unmarshal(e.raw, &inner); err != nil || chatErr != nil || senderErr != nil {
			h.logger.Warnf("[scheduled] kept edit %s of %s in %s is unreadable; dropped", e.id, msgID, chatJID)
		} else if _, err := h.process(&events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: e.isFromMe, IsGroup: chat.Server == types.GroupServer},
				ID:            e.id,
				Timestamp:     e.ts,
			},
			Message:    &inner,
			RawMessage: &inner,
		}); err != nil {
			h.logger.Errorf("[scheduled] kept edit %s of %s in %s NOT applied: %v", e.id, msgID, chatJID, err)
			continue
		}
		if _, err := h.store.db.Exec(`DELETE FROM scheduled_edits WHERE chat_jid = ? AND edit_id = ?`, chatJID, e.id); err != nil {
			h.logger.Warnf("[scheduled] cannot remove kept edit %s in %s: %v", e.id, chatJID, err)
		}
	}
}

// materialized records that a scheduled message reached messages by another road (a history
// sync delivered it in clear, i.e. after it was posted), so it is not waited for any more.
func (h *scheduledHandler) materialized(msgID, chatJID string) {
	if msgID == "" {
		return
	}
	res, err := h.store.db.Exec(
		`UPDATE scheduled_pending SET status = ?, revealed_at = ?, error = 'stored from history sync'
		WHERE msg_id = ? AND chat_jid = ? AND status = ?`,
		schedStatusRevealed, time.Now(), msgID, chatJID, schedStatusPending,
	)
	if err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			h.logger.Infof("[scheduled] message %s in %s arrived in clear through history sync; no longer waiting for its key", msgID, chatJID)
			// The copy from history may predate an edit that was kept for the reveal.
			h.mu.Lock()
			h.applyHeldEdits(msgID, chatJID)
			h.mu.Unlock()
		}
	}
}

// retryHeldEdits applies kept edits whose message is already revealed (the bridge stopped
// between the reveal and the edits, or the database refused an edit), and forgets the ones
// whose message was taken back. Called at startup, after retryPending's reveals.
func (h *scheduledHandler) retryHeldEdits() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, err := h.store.db.Exec(
		`DELETE FROM scheduled_edits WHERE EXISTS (
			SELECT 1 FROM scheduled_pending p
			WHERE p.msg_id = scheduled_edits.target_msg_id AND p.chat_jid = scheduled_edits.chat_jid AND p.status IN (?, ?))`,
		schedStatusCancelled, schedStatusRevoked,
	); err != nil {
		h.logger.Warnf("[scheduled] cannot drop kept edits of taken-back messages: %v", err)
	}
	// A message with kept edits that is already in messages but still pending (history sync
	// stored it and the bridge stopped before recording that): it is revealed, by definition.
	if _, err := h.store.db.Exec(
		`UPDATE scheduled_pending SET status = ?, revealed_at = ?, error = 'found in messages at startup'
		WHERE status = ?
		AND EXISTS (SELECT 1 FROM scheduled_edits e WHERE e.target_msg_id = scheduled_pending.msg_id AND e.chat_jid = scheduled_pending.chat_jid)
		AND EXISTS (SELECT 1 FROM messages m WHERE m.id = scheduled_pending.msg_id AND m.chat_jid = scheduled_pending.chat_jid)`,
		schedStatusRevealed, time.Now(), schedStatusPending,
	); err != nil {
		h.logger.Warnf("[scheduled] cannot reconcile pending messages that are already stored: %v", err)
	}
	rows, err := h.store.db.Query(
		`SELECT DISTINCT e.target_msg_id, e.chat_jid FROM scheduled_edits e
		JOIN scheduled_pending p ON p.msg_id = e.target_msg_id AND p.chat_jid = e.chat_jid
		WHERE p.status = ?`, schedStatusRevealed,
	)
	if err != nil {
		h.logger.Warnf("[scheduled] cannot list kept edits: %v", err)
		return
	}
	var targets [][2]string
	for rows.Next() {
		var t [2]string
		if rows.Scan(&t[0], &t[1]) == nil {
			targets = append(targets, t)
		}
	}
	rows.Close()
	for _, t := range targets {
		h.applyHeldEdits(t[0], t[1])
	}
}

// ---------------------------------------------------------------------------------------------
// Key / post arrive

// keyArrived records a reveal key and opens what it can open. released=true means the
// server let it out (the scheduled time came); false is our own message's inline key,
// usable only after the post notification.
func (h *scheduledHandler) keyArrived(rkid string, key []byte, scheduledTS int64, chatJID, source string, released bool) {
	if h.storeKey(rkid, key, scheduledTS, chatJID, source, released) {
		h.tryReveal(rkid)
	}
}

func (h *scheduledHandler) storeKey(rkid string, key []byte, scheduledTS int64, chatJID, source string, released bool) bool {
	_, err := h.store.db.Exec(
		`INSERT INTO scheduled_keys (reveal_key_id, reveal_key, scheduled_ts, released, source, chat_jid)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(reveal_key_id) DO UPDATE SET
			reveal_key = CASE WHEN excluded.reveal_key IS NOT NULL AND length(excluded.reveal_key) > 0 THEN excluded.reveal_key ELSE scheduled_keys.reveal_key END,
			scheduled_ts = CASE WHEN excluded.scheduled_ts > 0 THEN excluded.scheduled_ts ELSE scheduled_keys.scheduled_ts END,
			released = (scheduled_keys.released OR excluded.released),
			source = excluded.source,
			chat_jid = CASE WHEN excluded.chat_jid != '' THEN excluded.chat_jid ELSE scheduled_keys.chat_jid END`,
		rkid, key, scheduledTS, released, source, chatJID,
	)
	if err != nil {
		h.logger.Errorf("[scheduled] FAILED to store reveal key rkid=%s: %v", rkid, err)
		return false
	}
	return true
}

// postArrived handles the sender-side notification: the server posted (or failed to post)
// one of our own scheduled messages.
func (h *scheduledHandler) postArrived(rkid, status string, notifTS int64) {
	if rkid == "" {
		return
	}
	if status != "SUCCESS" {
		if _, err := h.store.db.Exec(
			`UPDATE scheduled_pending SET status = ?, error = ? WHERE reveal_key_id = ? AND status = ?`,
			schedStatusNotPosted, "post status "+status, rkid, schedStatusPending,
		); err != nil {
			h.logger.Warnf("[scheduled] cannot record post failure rkid=%s: %v", rkid, err)
		}
		_, _ = h.store.db.Exec(`UPDATE scheduled_keys SET post_status = ? WHERE reveal_key_id = ?`, status, rkid)
		return
	}
	_, err := h.store.db.Exec(
		`INSERT INTO scheduled_keys (reveal_key_id, scheduled_ts, released, source, post_status)
		VALUES (?, ?, 1, 'post', ?)
		ON CONFLICT(reveal_key_id) DO UPDATE SET
			released = 1,
			post_status = excluded.post_status,
			scheduled_ts = CASE WHEN scheduled_keys.scheduled_ts > 0 THEN scheduled_keys.scheduled_ts ELSE excluded.scheduled_ts END`,
		rkid, notifTS, status,
	)
	if err != nil {
		h.logger.Errorf("[scheduled] FAILED to record post rkid=%s: %v", rkid, err)
		return
	}
	h.tryReveal(rkid)
}

// retryPending opens whatever has both parts already (e.g. the bridge stopped between the
// key and the reveal). Called at startup.
func (h *scheduledHandler) retryPending() {
	rows, err := h.store.db.Query(
		`SELECT DISTINCT p.reveal_key_id FROM scheduled_pending p
		JOIN scheduled_keys k ON k.reveal_key_id = p.reveal_key_id
		WHERE p.status = ? AND k.released AND k.reveal_key IS NOT NULL AND length(k.reveal_key) > 0`,
		schedStatusPending,
	)
	if err != nil {
		h.logger.Warnf("[scheduled] cannot list pending reveals: %v", err)
		return
	}
	var rkids []string
	for rows.Next() {
		var rkid string
		if rows.Scan(&rkid) == nil {
			rkids = append(rkids, rkid)
		}
	}
	rows.Close()
	for _, rkid := range rkids {
		h.tryReveal(rkid)
	}
	h.retryHeldEdits()
	var waiting int
	if h.store.db.QueryRow(`SELECT COUNT(*) FROM scheduled_pending WHERE status = ?`, schedStatusPending).Scan(&waiting) == nil && waiting > 0 {
		h.logger.Infof("[scheduled] %d sealed message(s) waiting for their reveal key", waiting)
	}
}

type sealedRow struct {
	msgID, chatJID, senderJID string
	isFromMe                  bool
	receivedAt                time.Time
	payload, iv               []byte
}

// tryReveal opens every pending sealed message of rkid if its key is here and released.
func (h *scheduledHandler) tryReveal(rkid string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	var key []byte
	var scheduledTS int64
	var released bool
	err := h.store.db.QueryRow(
		`SELECT reveal_key, scheduled_ts, released FROM scheduled_keys WHERE reveal_key_id = ?`, rkid,
	).Scan(&key, &scheduledTS, &released)
	if err == sql.ErrNoRows {
		return
	}
	if err != nil {
		h.logger.Warnf("[scheduled] cannot read key rkid=%s: %v", rkid, err)
		return
	}
	if !released || len(key) == 0 {
		return
	}

	rows, err := h.store.db.Query(
		`SELECT msg_id, chat_jid, sender_jid, is_from_me, received_at, enc_payload, enc_iv
		FROM scheduled_pending WHERE reveal_key_id = ? AND status = ?`, rkid, schedStatusPending,
	)
	if err != nil {
		h.logger.Warnf("[scheduled] cannot read sealed messages rkid=%s: %v", rkid, err)
		return
	}
	var sealed []sealedRow
	for rows.Next() {
		var r sealedRow
		if err := rows.Scan(&r.msgID, &r.chatJID, &r.senderJID, &r.isFromMe, &r.receivedAt, &r.payload, &r.iv); err != nil {
			h.logger.Warnf("[scheduled] cannot scan sealed message rkid=%s: %v", rkid, err)
			continue
		}
		sealed = append(sealed, r)
	}
	rows.Close()

	for _, r := range sealed {
		status, errText := h.reveal(r, key, scheduledTS)
		if status == schedStatusPending {
			continue // the database refused the message: left pending, retried on the next connect
		}
		// h.mu is held since the rows were read, so the status is still pending here.
		if _, err := h.store.db.Exec(
			`UPDATE scheduled_pending SET status = ?, error = ?, revealed_at = ? WHERE msg_id = ? AND chat_jid = ? AND status = ?`,
			status, errText, time.Now(), r.msgID, r.chatJID, schedStatusPending,
		); err != nil {
			// Still pending: the next connect reveals it again and applies the kept edits
			// then. Applying them now would let that reveal put the old text back.
			h.logger.Warnf("[scheduled] cannot update status of %s in %s: %v", r.msgID, r.chatJID, err)
			continue
		}
		if status == schedStatusRevealed {
			h.applyHeldEdits(r.msgID, r.chatJID)
		}
	}
}

// openSealedPayload decrypts encPayload and returns the inner message.
func openSealedPayload(key, iv, payload []byte) (*waProto.Message, error) {
	if len(key) != scheduledRevealKeyLen {
		return nil, fmt.Errorf("reveal key is %d bytes, want %d", len(key), scheduledRevealKeyLen)
	}
	return whatsmeow.DecryptConditionalRevealMessage(&waE2E.Message{
		ConditionalRevealMessage: &waE2E.ConditionalRevealMessage{EncPayload: payload, EncIV: iv},
	}, key)
}

// revealTime picks the time the message is shown at: the scheduled time when known, never
// in the future, otherwise now.
func revealTime(scheduledTS int64, now time.Time) time.Time {
	if scheduledTS > 0 {
		if t := time.Unix(scheduledTS, 0); !t.After(now.Add(2 * time.Minute)) {
			return t
		}
	}
	return now
}

func (h *scheduledHandler) reveal(r sealedRow, key []byte, scheduledTS int64) (status string, errText *string) {
	fail := func(err error) (string, *string) {
		s := err.Error()
		h.logger.Errorf("[scheduled] cannot open %s in %s: %v (sealed payload kept)", r.msgID, r.chatJID, err)
		return schedStatusFailed, &s
	}
	inner, err := openSealedPayload(key, r.iv, r.payload)
	if err != nil {
		return fail(err)
	}
	if inner.GetConditionalRevealMessage() != nil {
		return fail(fmt.Errorf("inner message is sealed again"))
	}
	chat, err := types.ParseJID(r.chatJID)
	if err != nil {
		return fail(fmt.Errorf("chat jid %q: %w", r.chatJID, err))
	}
	sender, err := types.ParseJID(r.senderJID)
	if err != nil {
		return fail(fmt.Errorf("sender jid %q: %w", r.senderJID, err))
	}
	evt := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     chat,
				Sender:   sender,
				IsFromMe: r.isFromMe,
				IsGroup:  chat.Server == types.GroupServer,
			},
			ID:        r.msgID,
			Timestamp: revealTime(scheduledTS, time.Now()),
		},
		RawMessage: inner,
	}
	evt.UnwrapRaw()
	if h.process == nil {
		return fail(fmt.Errorf("bridge not ready"))
	}
	stored, err := h.process(evt)
	if err != nil {
		h.logger.Errorf("[scheduled] message %s in %s opened but NOT stored: %v (left pending, retried on the next connect)", r.msgID, r.chatJID, err)
		return schedStatusPending, nil
	}
	if stored {
		h.logger.Infof("[scheduled] message %s in %s revealed and stored (from_me=%v, shown at %s)",
			r.msgID, r.chatJID, r.isFromMe, evt.Info.Timestamp.Format("2006-01-02 15:04:05"))
		return schedStatusRevealed, nil
	}
	s := fmt.Sprintf("content not stored by the bridge, fields=%v", populatedFields(evt.Message))
	return schedStatusUnsupported, &s
}
