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
//	    {"data":{"xwa2_notify_scheduled_message_reveal":{"rkid":..,"rk":<base64>,"chat_jid":..,"sender_user_jid":..,"st":..}}}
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
// whatsmeow (since a05cc9d, 21 Dec 2026, tulir/whatsmeow#1402) hands all of this over:
// events.ScheduledMessageReveal, events.ScheduledMessagePost, the stanza key in
// Info.MsgMetaInfo.ScheduledMessage and DecryptConditionalRevealMessage. It is strict about
// the format (rk as standard padded base64, st as a JSON integer): a notification in another
// form is dropped with "Failed to unmarshal JSON in mex event" in the log.
//
// The sealed payload is kept in scheduled_pending from the moment it arrives, so a message
// whose key is missed stays there as pending instead of disappearing.

import (
	"database/sql"
	"fmt"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const (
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

		-- Until 22 Dec 2026 edits of still-sealed messages were kept here. Not any more.
		DROP TABLE IF EXISTS scheduled_edits;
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

	mu   sync.Mutex // one reveal at a time
	work chan func()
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
// Keys and posts, from whatsmeow events

// revealEvent handles the key the server releases at the scheduled time. whatsmeow has
// already checked that the key id is there and the key is 32 bytes.
func (h *scheduledHandler) revealEvent(evt *events.ScheduledMessageReveal) {
	rkid := evt.RevealKeyID
	key := append([]byte(nil), evt.RevealKey...)
	st := unixOrZero(evt.ScheduledTimestamp.Time)
	chatJID := ""
	if !evt.ChatJID.IsEmpty() {
		chatJID = evt.ChatJID.String()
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
// (whatsmeow puts it in MsgMetaInfo, complete or not at all). Not released: the message has
// not been posted yet. The key is written before the event handler returns, like the sealed
// payload: a stanza whatsmeow has handed over is not delivered a second time.
func (h *scheduledHandler) ownKeyArrived(info *types.MessageInfo) {
	meta := info.MsgMetaInfo.ScheduledMessage
	if meta == nil {
		return
	}
	st := unixOrZero(meta.ScheduledTimestamp)
	h.logger.Infof("[scheduled] own scheduled message %s: key in stanza (rkid=%s, st=%d, key_len=%d)", info.ID, meta.RevealKeyID, st, len(meta.RevealKey))
	if h.storeKey(meta.RevealKeyID, meta.RevealKey, st, "", "meta", false) {
		rkid := meta.RevealKeyID
		h.enqueue(func() { h.tryReveal(rkid) })
	}
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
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
	if len(keyFromMeta) == scheduledRevealKeyLen && rkidFromMeta == rkid {
		// Ours: wait for the post. Someone else's with a key: the phone already opened it.
		key := append([]byte(nil), keyFromMeta...)
		h.enqueue(func() { h.keyArrived(rkid, key, scheduledTS, chatJID, "history", !isFromMe) })
	} else {
		h.enqueue(func() { h.tryReveal(rkid) })
	}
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
		}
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
			// Still pending: the next connect reveals it again.
			h.logger.Warnf("[scheduled] cannot update status of %s in %s: %v", r.msgID, r.chatJID, err)
		}
	}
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
	inner, err := whatsmeow.DecryptConditionalRevealMessage(
		&waE2E.ConditionalRevealMessage{EncPayload: r.payload, EncIV: r.iv}, key)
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
