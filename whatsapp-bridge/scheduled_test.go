package main

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// seal does what WhatsApp Web's encryptWithRevealKey does: AES-256-GCM, 12-byte IV, no AAD.
func seal(t *testing.T, key, iv []byte, inner *waProto.Message) []byte {
	t.Helper()
	plain, err := proto.Marshal(inner)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	return gcm.Seal(nil, iv, plain, nil)
}

type schedFixture struct {
	t     *testing.T
	h     *scheduledHandler
	store *MessageStore
	key   []byte
	iv    []byte
	// failStore makes the next reveals fail the way a locked database does.
	failStore bool
	// failEdits does the same for edits only.
	failEdits bool
}

func newSchedFixture(t *testing.T) *schedFixture {
	t.Helper()
	store, err := NewMessageStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	h := newScheduledHandler(store, waLog.Noop)
	fx := &schedFixture{t: t, h: h, store: store, key: make([]byte, 32), iv: []byte("123456789012")}
	// Same storing as processMessage, without the client-dependent chat name lookup.
	h.process = func(evt *events.Message) (bool, error) {
		if fx.failStore {
			return false, fmt.Errorf("database is locked")
		}
		chat := evt.Info.Chat.String()
		if inner := evt.Message.GetAssociatedChildMessage().GetMessage(); inner != nil {
			evt.Message = inner
		}
		if pm := evt.Message.GetProtocolMessage(); pm.GetType() == waProto.ProtocolMessage_MESSAGE_EDIT {
			if fx.failEdits {
				return false, fmt.Errorf("database is locked")
			}
			_, err := store.UpdateMessageContent(pm.GetKey().GetID(), chat, evt.Info.Sender.ToNonAD().String(), evt.Info.IsFromMe,
				extractTextContent(pm.GetEditedMessage()), pm.GetTimestampMS())
			return false, err
		}
		content := extractTextContent(evt.Message)
		mediaType, filename, url, mk, sha, encSha, length := extractMediaInfo(evt.Message, evt.Info.ID)
		if content == "" && mediaType == "" {
			return false, nil
		}
		if err := store.StoreChat(chat, chat, evt.Info.Timestamp); err != nil {
			t.Fatal(err)
		}
		if err := store.StoreMessage(evt.Info.ID, chat, evt.Info.Sender.User, content, evt.Info.Timestamp,
			evt.Info.IsFromMe, mediaType, filename, url, mk, sha, encSha, length); err != nil {
			t.Fatal(err)
		}
		return true, nil
	}
	for i := range fx.key {
		fx.key[i] = byte(i + 1)
	}
	return fx
}

// flush waits until everything queued so far has run.
func (f *schedFixture) flush() {
	f.t.Helper()
	done := make(chan struct{})
	f.h.enqueue(func() { close(done) })
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		f.t.Fatal("scheduled work queue did not drain")
	}
}

func (f *schedFixture) sealedEvent(id, rkid string, fromMe bool, inner *waProto.Message) *events.Message {
	chat := types.NewJID("120363000000000001", types.GroupServer)
	sender := types.NewJID("111222333", types.HiddenUserServer)
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: fromMe, IsGroup: true},
			ID:            id,
			Timestamp:     time.Unix(1_797_000_000, 0),
		},
		Message: &waProto.Message{ConditionalRevealMessage: &waE2E.ConditionalRevealMessage{
			EncPayload:                   seal(f.t, f.key, f.iv, inner),
			EncIV:                        f.iv,
			ConditionalRevealMessageType: waE2E.ConditionalRevealMessage_SCHEDULED_MESSAGE.Enum(),
			RevealKeyID:                  proto.String(rkid),
		}},
	}
}

func (f *schedFixture) stored(id string) (content string, ts time.Time, fromMe, found bool) {
	f.t.Helper()
	err := f.store.db.QueryRow(`SELECT content, timestamp, is_from_me FROM messages WHERE id = ?`, id).Scan(&content, &ts, &fromMe)
	if err != nil {
		return "", time.Time{}, false, false
	}
	return content, ts, fromMe, true
}

func (f *schedFixture) status(id string) string {
	f.t.Helper()
	var s string
	if err := f.store.db.QueryRow(`SELECT status FROM scheduled_pending WHERE msg_id = ?`, id).Scan(&s); err != nil {
		return "(no row: " + err.Error() + ")"
	}
	return s
}

// revealNode / postNode build the mex notification the way the server sends it.
func revealNode(rkid string, key []byte, st string) *waBinary.Node {
	payload := fmt.Sprintf(`{"data":{"xwa2_notify_scheduled_message_reveal":{"rkid":%q,"rk":%q,"chat_jid":"120363000000000001@g.us","st":%s}}}`,
		rkid, base64.RawURLEncoding.EncodeToString(key), st)
	return &waBinary.Node{
		Tag:   "notification",
		Attrs: waBinary.Attrs{"type": "mex", "from": types.NewJID("120363000000000001", types.GroupServer), "t": "1797000900"},
		Content: []waBinary.Node{{
			Tag:     "update",
			Attrs:   waBinary.Attrs{"op_name": "NotificationScheduledMessageReveal"},
			Content: []byte(payload),
		}},
	}
}

func postNode(rkid, status string) *waBinary.Node {
	payload := fmt.Sprintf(`{"data":{"xwa2_notify_scheduled_message_post":{"rkid":%q,"status":%q}}}`, rkid, status)
	return &waBinary.Node{
		Tag:   "notification",
		Attrs: waBinary.Attrs{"type": "mex", "from": "s.whatsapp.net", "t": "1797000950"},
		Content: []waBinary.Node{{
			Tag:     "update",
			Attrs:   waBinary.Attrs{"op_name": "NotificationScheduledMessagePost"},
			Content: []byte(payload),
		}},
	}
}

// deliver hands a mex notification to the handler as whatsmeow does: the JSON is decoded
// into the event type (the fork's own parsing), then dispatched.
func (f *schedFixture) deliver(node *waBinary.Node) {
	f.t.Helper()
	update := node.GetChildByTag("update")
	var wrapper struct {
		Data struct {
			Reveal *events.ScheduledMessageReveal `json:"xwa2_notify_scheduled_message_reveal"`
			Post   *events.ScheduledMessagePost   `json:"xwa2_notify_scheduled_message_post"`
		} `json:"data"`
	}
	if err := json.Unmarshal(update.Content.([]byte), &wrapper); err != nil {
		f.t.Fatalf("mex payload: %v", err)
	}
	mex := events.MexNotificationData{
		Timestamp: node.AttrGetter().OptionalUnixTime("t"),
		OpName:    update.AttrGetter().OptionalString("op_name"),
	}
	switch {
	case wrapper.Data.Reveal != nil:
		wrapper.Data.Reveal.Mex = mex
		f.h.revealEvent(wrapper.Data.Reveal)
	case wrapper.Data.Post != nil:
		wrapper.Data.Post.Mex = mex
		f.h.postEvent(wrapper.Data.Post)
	default:
		f.t.Fatal("not a scheduled-message notification")
	}
}

func TestScheduledMessageThenKey(t *testing.T) {
	f := newSchedFixture(t)
	evt := f.sealedEvent("MSG1", "rk-1", false, &waProto.Message{Conversation: proto.String("Întrebarea zilei: ce ai mâncat?")})

	if !f.h.messageArrived(evt) {
		t.Fatal("sealed message not recognised")
	}
	f.flush()
	if _, _, _, found := f.stored("MSG1"); found {
		t.Fatal("message visible before its key arrived")
	}
	if got := f.status("MSG1"); got != schedStatusPending {
		t.Fatalf("status = %s, want pending", got)
	}

	f.deliver(revealNode("rk-1", f.key, "1797000900"))
	f.flush()

	content, ts, fromMe, found := f.stored("MSG1")
	if !found {
		t.Fatalf("message not stored after reveal (status %s)", f.status("MSG1"))
	}
	if content != "Întrebarea zilei: ce ai mâncat?" || fromMe {
		t.Fatalf("stored %q from_me=%v", content, fromMe)
	}
	if ts.Unix() != 1797000900 {
		t.Fatalf("timestamp = %d, want the scheduled time 1797000900", ts.Unix())
	}
	if got := f.status("MSG1"); got != schedStatusRevealed {
		t.Fatalf("status = %s, want revealed", got)
	}
}

func TestScheduledKeyThenMessage(t *testing.T) {
	f := newSchedFixture(t)
	f.deliver(revealNode("rk-2", f.key, `"1797000900000"`)) // string, in milliseconds
	f.flush()

	evt := f.sealedEvent("MSG2", "rk-2", false, &waProto.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("anunț")},
	})
	f.h.messageArrived(evt)
	f.flush()

	content, ts, _, found := f.stored("MSG2")
	if !found || content != "anunț" {
		t.Fatalf("found=%v content=%q status=%s", found, content, f.status("MSG2"))
	}
	if ts.Unix() != 1797000900 {
		t.Fatalf("timestamp = %d, want 1797000900 (milliseconds normalised)", ts.Unix())
	}
}

func TestScheduledOwnMessageWaitsForPost(t *testing.T) {
	f := newSchedFixture(t)
	st := time.Now().Add(-time.Minute).Unix()

	// Our own scheduled message: the stanza carries the key (here as hex), the payload is sealed.
	own := f.sealedEvent("MSG3", "rk-3", true, &waProto.Message{Conversation: proto.String("al meu")})
	own.Info.MsgMetaInfo = types.MsgMetaInfo{
		ScheduledRevealKeyID: "rk-3",
		ScheduledRevealKey:   []byte(hex.EncodeToString(f.key)),
		ScheduledTime:        time.Unix(st, 0),
	}
	f.h.messageArrived(own)
	f.flush()
	if _, _, _, found := f.stored("MSG3"); found {
		t.Fatal("own scheduled message stored before the server posted it")
	}

	f.deliver(postNode("rk-3", "SUCCESS"))
	f.flush()
	content, ts, fromMe, found := f.stored("MSG3")
	if !found || content != "al meu" || !fromMe {
		t.Fatalf("found=%v content=%q from_me=%v status=%s", found, content, fromMe, f.status("MSG3"))
	}
	if ts.Unix() != st {
		t.Fatalf("timestamp = %d, want the scheduled time %d", ts.Unix(), st)
	}
}

func TestScheduledOwnMessagePostFailure(t *testing.T) {
	f := newSchedFixture(t)
	f.h.keyArrived("rk-4", f.key, 0, "", "meta", false)
	f.h.messageArrived(f.sealedEvent("MSG4", "rk-4", true, &waProto.Message{Conversation: proto.String("x")}))
	f.deliver(postNode("rk-4", "FAILED"))
	f.flush()
	if _, _, _, found := f.stored("MSG4"); found {
		t.Fatal("stored a message the server did not post")
	}
	if got := f.status("MSG4"); got != schedStatusNotPosted {
		t.Fatalf("status = %s, want not_posted", got)
	}
}

func TestScheduledWrongKeyKeepsPayload(t *testing.T) {
	f := newSchedFixture(t)
	f.h.messageArrived(f.sealedEvent("MSG5", "rk-5", false, &waProto.Message{Conversation: proto.String("x")}))
	wrong := make([]byte, 32)
	f.deliver(revealNode("rk-5", wrong, "1797000900"))
	f.flush()
	if _, _, _, found := f.stored("MSG5"); found {
		t.Fatal("stored a message opened with the wrong key")
	}
	if got := f.status("MSG5"); got != schedStatusFailed {
		t.Fatalf("status = %s, want failed", got)
	}
	var n int
	if err := f.store.db.QueryRow(`SELECT length(enc_payload) FROM scheduled_pending WHERE msg_id = 'MSG5'`).Scan(&n); err != nil || n == 0 {
		t.Fatalf("sealed payload not kept after a failed reveal (len=%d, err=%v)", n, err)
	}
}

const testSenderJID = "111222333@lid"

func TestScheduledCancelledAndRedelivery(t *testing.T) {
	f := newSchedFixture(t)
	evt := f.sealedEvent("MSG6", "rk-6", false, &waProto.Message{Conversation: proto.String("x")})
	chat := evt.Info.Chat.String()
	f.h.messageArrived(evt)
	f.h.messageArrived(evt) // redelivered: must not fail or duplicate

	// Someone else in the group names the message: ignored.
	f.h.cancelled("MSG6", chat, "999@lid", false, true)
	if got := f.status("MSG6"); got != schedStatusPending {
		t.Fatalf("a stranger cancelled the message: status = %s", got)
	}
	f.h.cancelled("MSG6", chat, testSenderJID, true, true) // "from me" for a message that is not ours
	if got := f.status("MSG6"); got != schedStatusPending {
		t.Fatalf("a from_me cancellation applied to someone else's message: status = %s", got)
	}

	f.h.cancelled("MSG6", chat, testSenderJID, false, true)
	f.deliver(revealNode("rk-6", f.key, "1797000900"))
	f.flush()
	if _, _, _, found := f.stored("MSG6"); found {
		t.Fatal("an unscheduled message was revealed")
	}
	if got := f.status("MSG6"); got != schedStatusCancelled {
		t.Fatalf("status = %s, want cancelled", got)
	}
}

// A revoke that lands after the reveal (or was waiting for one in progress) removes the
// message again and does not get its status overwritten.
func TestScheduledRevokeAfterRevealRemovesMessage(t *testing.T) {
	f := newSchedFixture(t)
	evt := f.sealedEvent("MSG9", "rk-9", false, &waProto.Message{Conversation: proto.String("x")})
	f.h.messageArrived(evt)
	f.deliver(revealNode("rk-9", f.key, "1797000900"))
	f.flush()
	if _, _, _, found := f.stored("MSG9"); !found {
		t.Fatal("not revealed")
	}
	// The sender here is known by phone number in the event and by LID in the stored row.
	if err := f.store.StoreLIDMapping(testSenderJID, "40700000001@s.whatsapp.net", "test"); err != nil {
		t.Fatal(err)
	}
	f.h.cancelled("MSG9", evt.Info.Chat.String(), "40700000001:7@s.whatsapp.net", false, true)
	if _, _, _, found := f.stored("MSG9"); found {
		t.Fatal("revoked scheduled message still stored")
	}
	if got := f.status("MSG9"); got != schedStatusRevoked {
		t.Fatalf("status = %s, want revoked", got)
	}
	f.h.tryReveal("rk-9")
	if _, _, _, found := f.stored("MSG9"); found {
		t.Fatal("a later reveal attempt resurrected the revoked message")
	}
}

// The message was written but its status was not (database error or crash in between): an
// unschedule must still remove it.
func TestScheduledCancelRemovesMessageLeftBehindByFailedStatusWrite(t *testing.T) {
	f := newSchedFixture(t)
	evt := f.sealedEvent("MSG14", "rk-14", false, &waProto.Message{Conversation: proto.String("x")})
	chat := evt.Info.Chat.String()
	f.h.messageArrived(evt)
	f.flush()
	ts := time.Unix(1_797_000_900, 0)
	if err := f.store.StoreChat(chat, chat, ts); err != nil {
		t.Fatal(err)
	}
	if err := f.store.StoreMessage("MSG14", chat, "111222333", "x", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	f.h.cancelled("MSG14", chat, testSenderJID, false, true)
	if _, _, _, found := f.stored("MSG14"); found {
		t.Fatal("message left in the database after its sender took it back")
	}
	if got := f.status("MSG14"); got != schedStatusCancelled {
		t.Fatalf("status = %s, want cancelled", got)
	}
}

func TestScheduledMaterializedByHistory(t *testing.T) {
	f := newSchedFixture(t)
	evt := f.sealedEvent("MSG15", "rk-15", false, &waProto.Message{Conversation: proto.String("x")})
	f.h.messageArrived(evt)
	f.flush()
	f.h.materialized("MSG15", evt.Info.Chat.String())
	if got := f.status("MSG15"); got != schedStatusRevealed {
		t.Fatalf("status = %s, want revealed", got)
	}
}

// A group admin revokes a scheduled message whose reveal is already queued: the revoke was
// honoured for the stored copy, so the reveal must not bring the message back.
func TestScheduledRevokeByAdminBeatsQueuedReveal(t *testing.T) {
	f := newSchedFixture(t)
	evt := f.sealedEvent("MSG16", "rk-16", false, &waProto.Message{Conversation: proto.String("x")})
	chat := evt.Info.Chat.String()
	f.h.messageArrived(evt)
	f.flush()
	// Hold the worker, queue the key behind it, then revoke as someone else (checkSender=false).
	release := make(chan struct{})
	f.h.enqueue(func() { <-release })
	f.deliver(revealNode("rk-16", f.key, "1797000900"))
	cancelDone := make(chan struct{})
	go func() { f.h.cancelled("MSG16", chat, "999@lid", false, false); close(cancelDone) }()
	close(release)
	<-cancelDone
	f.flush()
	if _, _, _, found := f.stored("MSG16"); found {
		t.Fatal("a revoked scheduled message was restored by its queued reveal")
	}
	if got := f.status("MSG16"); got != schedStatusRevoked && got != schedStatusCancelled {
		t.Fatalf("status = %s, want revoked or cancelled", got)
	}
	// The same person may not unschedule (checkSender=true) someone else's message.
	evt2 := f.sealedEvent("MSG17", "rk-17", false, &waProto.Message{Conversation: proto.String("x")})
	f.h.messageArrived(evt2)
	f.h.cancelled("MSG17", chat, "999@lid", false, true)
	if got := f.status("MSG17"); got != schedStatusPending {
		t.Fatalf("a stranger unscheduled the message: status = %s", got)
	}
}

// An edit that reaches the handler while the reveal is only queued must find the row.
func TestScheduledEditWaitsForQueuedReveal(t *testing.T) {
	f := newSchedFixture(t)
	evt := f.sealedEvent("MSG18", "rk-18", false, &waProto.Message{Conversation: proto.String("înainte")})
	chat := evt.Info.Chat.String()
	f.h.messageArrived(evt)
	f.flush()
	release := make(chan struct{})
	f.h.enqueue(func() { <-release })
	f.deliver(revealNode("rk-18", f.key, "1797000900"))
	waited := make(chan struct{})
	go func() { f.h.waitForReveal("MSG18", chat); close(waited) }()
	select {
	case <-waited:
		t.Fatal("waitForReveal returned while the reveal was still queued")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-waited
	if n, err := f.store.UpdateMessageContent("MSG18", chat, testSenderJID, false, "după", 1); err != nil || n != 1 {
		t.Fatalf("edit after waiting not applied: n=%d err=%v", n, err)
	}
}

func editEvent(id, targetID, text string, sender types.JID, fromMe bool, editMS int64) *events.Message {
	chat := types.NewJID("120363000000000001", types.GroupServer)
	msg := &waProto.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key:           &waCommon.MessageKey{ID: proto.String(targetID)},
		EditedMessage: &waProto.Message{Conversation: proto.String(text)},
		TimestampMS:   proto.Int64(editMS),
	}}
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: fromMe, IsGroup: true},
			ID:            id,
			Timestamp:     time.UnixMilli(editMS),
		},
		Message: msg, RawMessage: msg,
	}
}

// An edit that comes before the reveal key (whatsmeow hands events over in stanza order,
// so the key may still be behind it) is kept and applied when the message is revealed.
func TestScheduledEditBeforeRevealIsApplied(t *testing.T) {
	f := newSchedFixture(t)
	sender := types.NewJID("111222333", types.HiddenUserServer)
	f.h.messageArrived(f.sealedEvent("MSG20", "rk-20", false, &waProto.Message{Conversation: proto.String("înainte")}))
	f.flush()

	// A stranger's edit is kept too, and refused when applied; the sender's two edits win in order.
	stranger := editEvent("EDIT0", "MSG20", "al altcuiva", types.NewJID("999", types.HiddenUserServer), false, 1_797_000_100_000)
	first := editEvent("EDIT1", "MSG20", "după", sender, false, 1_797_000_200_000)
	second := editEvent("EDIT2", "MSG20", "după a doua", sender, false, 1_797_000_300_000)
	for _, e := range []*events.Message{stranger, first, second, second} { // the last one redelivered
		f.h.waitForReveal("MSG20", e.Info.Chat.String())
		if !f.h.holdEdit(e) {
			t.Fatalf("edit %s of a sealed message not kept", e.Info.ID)
		}
	}
	if _, _, _, found := f.stored("MSG20"); found {
		t.Fatal("message visible before its key arrived")
	}

	f.deliver(revealNode("rk-20", f.key, "1797000900"))
	f.flush()
	content, _, _, found := f.stored("MSG20")
	if !found || content != "după a doua" {
		t.Fatalf("found=%v content=%q, want the last edit of the sender", found, content)
	}
	var n int
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM scheduled_edits`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("kept edits left behind: %d (err %v)", n, err)
	}

	// Once revealed, edits take the normal road.
	if f.h.holdEdit(editEvent("EDIT3", "MSG20", "x", sender, false, 1_797_000_400_000)) {
		t.Fatal("kept an edit of a message that is already revealed")
	}
	// Not a scheduled message at all.
	if f.h.holdEdit(editEvent("EDIT4", "OTHER", "x", sender, false, 1_797_000_400_000)) {
		t.Fatal("kept an edit of an ordinary message")
	}
}

// An edit the database refused is not thrown away: it is applied on the next connect.
func TestScheduledKeptEditSurvivesStoreFailure(t *testing.T) {
	f := newSchedFixture(t)
	sender := types.NewJID("111222333", types.HiddenUserServer)
	f.h.messageArrived(f.sealedEvent("MSG23", "rk-23", false, &waProto.Message{Conversation: proto.String("înainte")}))
	f.flush()
	if !f.h.holdEdit(editEvent("EDIT6", "MSG23", "după", sender, false, 1_797_000_200_000)) {
		t.Fatal("edit not kept")
	}
	f.failEdits = true
	f.deliver(revealNode("rk-23", f.key, "1797000900"))
	f.flush()
	if content, _, _, found := f.stored("MSG23"); !found || content != "înainte" {
		t.Fatalf("found=%v content=%q", found, content)
	}
	var n int
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM scheduled_edits`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the refused edit was dropped: %d left (err %v)", n, err)
	}
	f.failEdits = false
	f.h.retryPending() // next connect
	if content, _, _, _ := f.stored("MSG23"); content != "după" {
		t.Fatalf("content = %q after the retry, want the edit", content)
	}
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM scheduled_edits`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("applied edit left behind: %d (err %v)", n, err)
	}
}

// The message reaches messages through a history sync (text from before the edit): the
// kept edit is applied there too.
func TestScheduledKeptEditAppliedWhenMaterializedByHistory(t *testing.T) {
	f := newSchedFixture(t)
	sender := types.NewJID("111222333", types.HiddenUserServer)
	evt := f.sealedEvent("MSG24", "rk-24", false, &waProto.Message{Conversation: proto.String("înainte")})
	chat := evt.Info.Chat.String()
	f.h.messageArrived(evt)
	f.flush()
	if !f.h.holdEdit(editEvent("EDIT7", "MSG24", "după", sender, false, 1_797_000_200_000)) {
		t.Fatal("edit not kept")
	}
	if err := f.store.StoreChat(chat, chat, evt.Info.Timestamp); err != nil {
		t.Fatal(err)
	}
	if err := f.store.StoreMessage("MSG24", chat, sender.User, "înainte", evt.Info.Timestamp, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	f.h.materialized("MSG24", chat)
	if content, _, _, _ := f.stored("MSG24"); content != "după" {
		t.Fatalf("content = %q, want the kept edit", content)
	}
	var n int
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM scheduled_edits`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("kept edit left behind: %d (err %v)", n, err)
	}
}

// History sync stored the message, the bridge stopped before recording it, and the key
// never came: the kept edit is still applied on the next connect.
func TestScheduledKeptEditAppliedAfterInterruptedHistorySync(t *testing.T) {
	f := newSchedFixture(t)
	sender := types.NewJID("111222333", types.HiddenUserServer)
	evt := f.sealedEvent("MSG25", "rk-25", false, &waProto.Message{Conversation: proto.String("înainte")})
	chat := evt.Info.Chat.String()
	f.h.messageArrived(evt)
	// A second sealed message, with a kept edit but not stored anywhere: must stay pending.
	f.h.messageArrived(f.sealedEvent("MSG26", "rk-26", false, &waProto.Message{Conversation: proto.String("x")}))
	f.flush()
	for id, target := range map[string]string{"EDIT8": "MSG25", "EDIT9": "MSG26"} {
		if !f.h.holdEdit(editEvent(id, target, "după", sender, false, 1_797_000_200_000)) {
			t.Fatalf("edit of %s not kept", target)
		}
	}
	if err := f.store.StoreChat(chat, chat, evt.Info.Timestamp); err != nil {
		t.Fatal(err)
	}
	if err := f.store.StoreMessage("MSG25", chat, sender.User, "înainte", evt.Info.Timestamp, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	// materialized never ran. Next connect:
	f.h.retryPending()
	if content, _, _, _ := f.stored("MSG25"); content != "după" {
		t.Fatalf("content = %q, want the kept edit", content)
	}
	if got := f.status("MSG25"); got != schedStatusRevealed {
		t.Fatalf("status = %s, want revealed", got)
	}
	if got := f.status("MSG26"); got != schedStatusPending {
		t.Fatalf("a message that is not stored was marked %s", got)
	}
	var n int
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM scheduled_edits`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("kept edits = %d, want only the one still waiting (err %v)", n, err)
	}
}

func TestScheduledCancelDropsKeptEdits(t *testing.T) {
	f := newSchedFixture(t)
	sender := types.NewJID("111222333", types.HiddenUserServer)
	evt := f.sealedEvent("MSG21", "rk-21", false, &waProto.Message{Conversation: proto.String("x")})
	f.h.messageArrived(evt)
	f.flush()
	if !f.h.holdEdit(editEvent("EDIT5", "MSG21", "y", sender, false, 1_797_000_200_000)) {
		t.Fatal("edit not kept")
	}
	f.h.cancelled("MSG21", evt.Info.Chat.String(), testSenderJID, false, true)
	var n int
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM scheduled_edits`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("kept edits survive a cancellation: %d (err %v)", n, err)
	}
}

// The key of our own message is in the database when the event handler returns, without
// waiting for the worker: whatsmeow does not deliver the stanza a second time.
func TestScheduledOwnKeyStoredBeforeHandlerReturns(t *testing.T) {
	f := newSchedFixture(t)
	block := make(chan struct{})
	f.h.enqueue(func() { <-block }) // the worker is busy
	defer close(block)
	own := f.sealedEvent("MSG22", "rk-22", true, &waProto.Message{Conversation: proto.String("al meu")})
	own.Info.MsgMetaInfo = types.MsgMetaInfo{ScheduledRevealKeyID: "rk-22", ScheduledRevealKey: f.key, ScheduledTime: time.Unix(1_797_000_900, 0)}
	f.h.messageArrived(own)
	var keyLen int
	var released bool
	if err := f.store.db.QueryRow(`SELECT length(reveal_key), released FROM scheduled_keys WHERE reveal_key_id = 'rk-22'`).Scan(&keyLen, &released); err != nil {
		t.Fatalf("own key not stored synchronously: %v", err)
	}
	if keyLen != 32 || released {
		t.Fatalf("key_len=%d released=%v, want 32 and not released", keyLen, released)
	}
}

func TestMexShapeHidesUnknownNames(t *testing.T) {
	got := mexShape([]byte(`{"data":{"xwa2_notify_scheduled_message_reveal":{"rkid":"a","40712345678":"x","chat_jid":"123@secret.example"},"40799999999@lid":{"a":1}}}`))
	want := "xwa2_notify_scheduled_message_reveal{chat_jid=string(len=18)[server=other], rkid=string(len=1), other_fields=1} other_names=1"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestScheduledStoreFailureIsRetried(t *testing.T) {
	f := newSchedFixture(t)
	f.failStore = true
	f.h.messageArrived(f.sealedEvent("MSG10", "rk-10", false, &waProto.Message{Conversation: proto.String("revine")}))
	f.deliver(revealNode("rk-10", f.key, "1797000900"))
	f.flush()
	if got := f.status("MSG10"); got != schedStatusPending {
		t.Fatalf("status after a failed write = %s, want pending", got)
	}
	f.failStore = false
	f.h.retryPending()
	if content, _, _, found := f.stored("MSG10"); !found || content != "revine" {
		t.Fatalf("not stored on retry (status %s)", f.status("MSG10"))
	}
}

func TestScheduledOwnPendingFromHistory(t *testing.T) {
	f := newSchedFixture(t)
	chat := "40700000002@s.whatsapp.net"
	inner := &waProto.Message{Conversation: proto.String("mâine la 9")}
	st := time.Now().Add(time.Hour).Unix()

	if !f.h.historyOwnPending(chat, "MSG11", "40720000000@s.whatsapp.net", inner, "rk-11", f.key, st) {
		t.Fatal("own pending scheduled message not held")
	}
	f.flush()
	if _, _, _, found := f.stored("MSG11"); found {
		t.Fatal("own scheduled message from history stored as sent before the post")
	}
	f.deliver(postNode("rk-11", "SUCCESS"))
	f.flush()
	content, _, fromMe, found := f.stored("MSG11")
	if !found || content != "mâine la 9" || !fromMe {
		t.Fatalf("found=%v content=%q from_me=%v status=%s", found, content, fromMe, f.status("MSG11"))
	}

	// Past its time but still carrying the metadata: not posted (failed or cancelled), so
	// it is held too, never stored as sent.
	if !f.h.historyOwnPending(chat, "MSG12", "40720000000@s.whatsapp.net", inner, "rk-12", f.key, time.Now().Add(-time.Hour).Unix()) {
		t.Fatal("a scheduled message past its time was handed back to be stored as sent")
	}
	// Without a key: not a pending one, the caller stores it.
	if f.h.historyOwnPending(chat, "MSG13", "40720000000@s.whatsapp.net", inner, "rk-13", nil, st) {
		t.Fatal("held a message without a reveal key")
	}
}

func TestScheduledMediaWithCaptionAndAlbumChild(t *testing.T) {
	f := newSchedFixture(t)
	img := &waProto.Message{AssociatedChildMessage: &waE2E.FutureProofMessage{Message: &waProto.Message{
		ImageMessage: &waE2E.ImageMessage{
			Caption:  proto.String("meniul de mâine"),
			URL:      proto.String("https://mmg.whatsapp.net/x"),
			MediaKey: []byte{9, 9, 9},
		},
	}}}
	f.h.messageArrived(f.sealedEvent("MSG7", "rk-7", false, img))
	f.deliver(revealNode("rk-7", f.key, "1797000900"))
	f.flush()
	var content, mediaType string
	if err := f.store.db.QueryRow(`SELECT content, media_type FROM messages WHERE id = 'MSG7'`).Scan(&content, &mediaType); err != nil {
		t.Fatalf("not stored: %v (status %s)", err, f.status("MSG7"))
	}
	if content != "meniul de mâine" || mediaType != "image" {
		t.Fatalf("content=%q media_type=%q", content, mediaType)
	}
}

func TestScheduledUnsupportedContentIsKept(t *testing.T) {
	f := newSchedFixture(t)
	f.h.messageArrived(f.sealedEvent("MSG8", "rk-8", false, &waProto.Message{
		LocationMessage: &waE2E.LocationMessage{DegreesLatitude: proto.Float64(44.4)},
	}))
	f.deliver(revealNode("rk-8", f.key, "1797000900"))
	f.flush()
	if got := f.status("MSG8"); got != schedStatusUnsupported {
		t.Fatalf("status = %s, want unsupported", got)
	}
	var errText string
	_ = f.store.db.QueryRow(`SELECT error FROM scheduled_pending WHERE msg_id = 'MSG8'`).Scan(&errText)
	if !strings.Contains(errText, "locationMessage") {
		t.Fatalf("error = %q, want the field name", errText)
	}
}

// captureLogger keeps what was logged, to check what the tap writes.
type captureLogger struct {
	waLog.Logger
	mu    sync.Mutex
	lines []string
}

func (c *captureLogger) Infof(msg string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, fmt.Sprintf(msg, args...))
}

func (c *captureLogger) all() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.lines, "\n")
}

func TestScheduledTapOnlyDescribes(t *testing.T) {
	f := newSchedFixture(t)
	f.h.messageArrived(f.sealedEvent("MSG9", "rk-9", false, &waProto.Message{Conversation: proto.String("x")}))
	f.flush()
	capture := &captureLogger{Logger: waLog.Noop}
	f.h.logger = capture // from here on, only what the tap writes
	logger := f.h.tap(waLog.Noop)

	logger.Sub("Send").Debugf("%s", revealNode("rk-9", f.key, "1")) // not the Recv module
	logger.Sub("Recv").Debugf("%s", "plain string")
	logger.Sub("Recv").Debugf("%s", &waBinary.Node{Tag: "notification", Attrs: waBinary.Attrs{"type": "devices"}})
	logger.Sub("Recv").Debugf("%s", &waBinary.Node{Tag: "notification", Attrs: waBinary.Attrs{"type": "mex"},
		Content: []waBinary.Node{{Tag: "update", Attrs: waBinary.Attrs{"op_name": "NotificationNewsletterJoin"}, Content: []byte(`{"data":{}}`)}}})
	logger.Sub("Recv").Debugf("%s", &waBinary.Node{Tag: "message", Attrs: waBinary.Attrs{"id": "X"},
		Content: []waBinary.Node{{Tag: "meta", Attrs: waBinary.Attrs{"polltype": "creation"}}}})
	// The real thing, through the tap: described, but the key is NOT taken from here.
	logger.Sub("Recv").Debugf("%s", revealNode("rk-9", f.key, "1797000900"))
	logger.Sub("Recv").Debugf("%s", postNode("rk-9", "SUCCESS"))
	logger.Sub("Recv").Debugf("%s", &waBinary.Node{Tag: "message", Attrs: waBinary.Attrs{"id": "MSGSECRETID"},
		Content: []waBinary.Node{{Tag: "meta", Attrs: waBinary.Attrs{"type": "scheduled_message", "st": "1797000900"},
			Content: []waBinary.Node{{Tag: "key", Attrs: waBinary.Attrs{"rkid": "rk-9"}, Content: f.key}}}}})
	f.flush()

	var n int
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM scheduled_keys`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the tap stored keys: %d (err %v)", n, err)
	}
	if got := f.status("MSG9"); got != schedStatusPending {
		t.Fatalf("the tap revealed a message: status = %s", got)
	}
	if f.h.nodesSeen.Load() == 0 {
		t.Fatal("tap did not count the nodes")
	}
	logged := capture.all()
	for _, want := range []string{
		"raw mex NotificationScheduledMessageReveal: xwa2_notify_scheduled_message_reveal{chat_jid=string(len=23)[server=g.us], rk=string(len=43)[padding=false, url_chars=",
		"rkid=string(len=4), st=number(10 chars, integer=true)}",
		"raw mex NotificationScheduledMessagePost: xwa2_notify_scheduled_message_post{rkid=string(len=4), status=string(len=7)}",
		"raw scheduled meta: <key> content_bytes=32 (bytes=true), rkid_len=4, st_digits=10",
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log is missing %q:\n%s", want, logged)
		}
	}
	for _, secret := range []string{base64.RawURLEncoding.EncodeToString(f.key), "rk-9", "120363000000000001", "1797000900", "MSGSECRETID"} {
		if strings.Contains(logged, secret) {
			t.Fatalf("log shows a value (%q):\n%s", secret, logged)
		}
	}
}

func TestMexShapeVariants(t *testing.T) {
	got := mexShape([]byte(`{"data":{"xwa2_notify_scheduled_message_reveal":{"rkid":"a","rk":"ab+/==","chat_jid":null,"st":"1797000900"}}}`))
	want := "xwa2_notify_scheduled_message_reveal{chat_jid=null, rk=string(len=6)[padding=true, url_chars=false, std_chars=true], rkid=string(len=1), st=string(len=10)[numeric=true]}"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got := mexShape([]byte(`not json`)); got != "unparsable (8 bytes)" {
		t.Fatalf("got %s", got)
	}
}

// The fork decodes the key leniently (padding optional, either alphabet) and takes the
// scheduled time as a number or a string; a key of the wrong length is refused here.
func TestScheduledRevealFormats(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(250 - i) // forces '-' / '_' vs '+' / '/' to differ between alphabets
	}
	i := 0
	for name, enc := range map[string]*base64.Encoding{
		"rawurl": base64.RawURLEncoding, "url": base64.URLEncoding, "rawstd": base64.RawStdEncoding, "std": base64.StdEncoding,
	} {
		for _, st := range []string{"1797000900", `"1797000900"`, "null"} {
			i++
			f := newSchedFixture(t)
			f.key = key
			id, rkid := fmt.Sprintf("FMT%d", i), fmt.Sprintf("rk-fmt-%d", i)
			f.h.messageArrived(f.sealedEvent(id, rkid, false, &waProto.Message{Conversation: proto.String("x")}))
			node := revealNode(rkid, key, st)
			payload := strings.Replace(string(node.Content.([]waBinary.Node)[0].Content.([]byte)),
				base64.RawURLEncoding.EncodeToString(key), enc.EncodeToString(key), 1)
			node.Content.([]waBinary.Node)[0].Content = []byte(payload)
			f.deliver(node)
			f.flush()
			if got := f.status(id); got != schedStatusRevealed {
				t.Fatalf("%s, st=%s: status = %s", name, st, got)
			}
		}
	}

	f := newSchedFixture(t)
	f.h.messageArrived(f.sealedEvent("SHORT", "rk-short", false, &waProto.Message{Conversation: proto.String("x")}))
	f.deliver(revealNode("rk-short", key[:16], "1797000900"))
	f.flush()
	if got := f.status("SHORT"); got != schedStatusPending {
		t.Fatalf("a 16-byte key was used: status = %s", got)
	}
}

func TestRevealTimeNeverInTheFuture(t *testing.T) {
	now := time.Unix(1_797_000_000, 0)
	if got := revealTime(now.Unix()-3600, now); got.Unix() != now.Unix()-3600 {
		t.Fatalf("past scheduled time not kept: %v", got)
	}
	if got := revealTime(now.Unix()+3600, now); !got.Equal(now) {
		t.Fatalf("future scheduled time not clamped: %v", got)
	}
	if got := revealTime(0, now); !got.Equal(now) {
		t.Fatalf("unknown scheduled time: %v", got)
	}
}

func TestEditUpdatesOnlyTheSendersMessage(t *testing.T) {
	store, err := NewMessageStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	chat := "120363000000000001@g.us"
	ts := time.Unix(1_797_000_000, 0)
	if err := store.StoreChat(chat, "g", ts); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreMessage("E1", chat, "111", "înainte", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if n, err := store.UpdateMessageContent("E1", chat, "999", false, "fals", 0); err != nil || n != 0 {
		t.Fatalf("edit from another sender applied: n=%d err=%v", n, err)
	}
	if n, err := store.UpdateMessageContent("E1", chat, "111", true, "fals", 0); err != nil || n != 0 {
		t.Fatalf("from_me edit applied to someone else's message: n=%d err=%v", n, err)
	}
	if n, err := store.UpdateMessageContent("E1", chat, "111", false, "după", 0); err != nil || n != 1 {
		t.Fatalf("legit edit not applied: n=%d err=%v", n, err)
	}

	// Edits are ordered by their own timestamp: an older one arriving late is dropped.
	if n, _ := store.UpdateMessageContent("E1", chat, "111@lid", false, "a doua", 2000); n != 1 {
		t.Fatal("newer edit not applied")
	}
	if n, _ := store.UpdateMessageContent("E1", chat, "111@lid", false, "prima", 1000); n != 0 {
		t.Fatal("an older edit overwrote a newer one")
	}
	// Equal digits in different namespaces are different people.
	if err := store.StoreMessage("E5", chat, "40700000020@lid", "a", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.UpdateMessageContent("E5", chat, "40700000020@s.whatsapp.net", false, "fals", 0); n != 0 {
		t.Fatal("a phone number with the digits of someone's LID edited their message")
	}

	// History sync stores group senders as full JIDs; the live edit has the bare user.
	if err := store.StoreMessage("E2", chat, "222@lid", "a", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.UpdateMessageContent("E2", chat, "222", false, "b", 0); n != 1 {
		t.Fatal("edit rejected because the stored sender is a full JID")
	}
	// Same person, phone number now, LID then.
	if err := store.StoreLIDMapping("222@lid", "40700000009@s.whatsapp.net", "test"); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.UpdateMessageContent("E2", chat, "40700000009", false, "c", 0); n != 1 {
		t.Fatal("edit rejected across a LID / phone number change of the same person")
	}
	// A mapping row written with a device suffix (as the bridge did until 15 Dec 2026).
	if err := store.StoreMessage("E4", chat, "333@lid", "a", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreLIDMapping("333:12@lid", "40700000010:12@s.whatsapp.net", "test"); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.UpdateMessageContent("E4", chat, "40700000010", false, "b", 0); n != 1 {
		t.Fatal("edit rejected: mapping row with a device suffix not matched")
	}
	// status@broadcast holds statuses of many people under one chat: sender is checked.
	statusChat := "status@broadcast"
	if err := store.StoreChat(statusChat, "s", ts); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreMessage("S1", statusChat, "40700000011", "al Alicei", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.UpdateMessageContent("S1", statusChat, "40700000012", false, "fals", 0); n != 0 {
		t.Fatal("another contact edited someone's status")
	}
	// One-to-one chat: the peer is the only other sender, whatever shape its id has.
	peer := "40700000003@s.whatsapp.net"
	if err := store.StoreChat(peer, "p", ts); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreMessage("E3", peer, "40700000003", "a", ts, false, "image", "f.jpg", "u", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.UpdateMessageContent("E3", peer, "55555", false, "", 0); n != 1 {
		t.Fatal("caption removal in a private chat not applied")
	}
	var content string
	_ = store.db.QueryRow(`SELECT content FROM messages WHERE id = 'E1'`).Scan(&content)
	if content != "a doua" {
		t.Fatalf("content = %q, want the newest edit", content)
	}
}
