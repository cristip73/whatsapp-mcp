package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	waStore "go.mau.fi/whatsmeow/store"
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
	// client is a whatsmeow client that is never connected: notifications are parsed by
	// whatsmeow's own code and reach the handler as events, as in the bridge.
	client *whatsmeow.Client
	key    []byte
	iv     []byte
	// failStore makes the next reveals fail the way a locked database does.
	failStore bool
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
	fx.client = whatsmeow.NewClient(waStore.NoopDevice, waLog.Noop)
	fx.client.AddEventHandler(func(evt any) {
		switch v := evt.(type) {
		case *events.ScheduledMessageReveal:
			h.revealEvent(v)
		case *events.ScheduledMessagePost:
			h.postEvent(v)
		}
	})
	// Same storing as processMessage, without the client-dependent chat name lookup.
	h.process = func(evt *events.Message) (bool, error) {
		if fx.failStore {
			return false, fmt.Errorf("database is locked")
		}
		chat := evt.Info.Chat.String()
		if inner := evt.Message.GetAssociatedChildMessage().GetMessage(); inner != nil {
			evt.Message = inner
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

// revealNode / postNode build the mex notification the way the server sends it (the reveal
// as captured live for tulir/whatsmeow#1402: rk in standard padded base64, st an integer).
func revealNode(rkid string, key []byte, st string) *waBinary.Node {
	return revealNodeWithKey(rkid, base64.StdEncoding.EncodeToString(key), st)
}

func revealNodeWithKey(rkid, rk, st string) *waBinary.Node {
	payload := fmt.Sprintf(`{"data":{"xwa2_notify_scheduled_message_reveal":{"rkid":%q,"rk":%q,"chat_jid":"120363000000000001@g.us","sender_user_jid":"111222333@lid","st":%s}}}`,
		rkid, rk, st)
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

// deliver hands a mex notification to whatsmeow, which parses it and dispatches the event.
func (f *schedFixture) deliver(node *waBinary.Node) {
	f.t.Helper()
	f.client.DangerousInternals().HandleMexNotification(context.Background(), node)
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
	f.deliver(revealNode("rk-2", f.key, "1797000900"))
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
		t.Fatalf("timestamp = %d, want 1797000900", ts.Unix())
	}
}

func TestScheduledOwnMessageWaitsForPost(t *testing.T) {
	f := newSchedFixture(t)
	st := time.Now().Add(-time.Minute).Unix()

	// Our own scheduled message: the stanza carries the key, the payload is sealed.
	own := f.sealedEvent("MSG3", "rk-3", true, &waProto.Message{Conversation: proto.String("al meu")})
	own.Info.MsgMetaInfo.ScheduledMessage = &types.ScheduledMessageMeta{
		RevealKeyID: "rk-3", RevealKey: f.key, ScheduledTimestamp: time.Unix(st, 0),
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

// The key of our own message is in the database when the event handler returns, without
// waiting for the worker: whatsmeow does not deliver the stanza a second time.
func TestScheduledOwnKeyStoredBeforeHandlerReturns(t *testing.T) {
	f := newSchedFixture(t)
	block := make(chan struct{})
	f.h.enqueue(func() { <-block }) // the worker is busy
	defer close(block)
	own := f.sealedEvent("MSG22", "rk-22", true, &waProto.Message{Conversation: proto.String("al meu")})
	own.Info.MsgMetaInfo.ScheduledMessage = &types.ScheduledMessageMeta{
		RevealKeyID: "rk-22", RevealKey: f.key, ScheduledTimestamp: time.Unix(1_797_000_900, 0),
	}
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

// whatsmeow is strict about the reveal notification (rk in standard padded base64, 32 bytes).
// One in another form never becomes an event: the message stays pending, payload kept, and
// whatsmeow's log says why. This is what a format change on WhatsApp's side would look like.
func TestScheduledRevealInAnotherFormatStaysPending(t *testing.T) {
	f := newSchedFixture(t)
	for i := range f.key {
		f.key[i] = byte(250 - i) // '-' and '_' in the URL alphabet
	}
	f.h.messageArrived(f.sealedEvent("FMT1", "rk-fmt", false, &waProto.Message{Conversation: proto.String("x")}))
	f.deliver(revealNodeWithKey("rk-fmt", base64.RawURLEncoding.EncodeToString(f.key), "1797000900"))
	f.deliver(revealNode("rk-fmt", f.key[:16], "1797000900"))
	f.flush()
	if got := f.status("FMT1"); got != schedStatusPending {
		t.Fatalf("status = %s, want pending", got)
	}
	// The same key in the expected form still opens it.
	f.deliver(revealNode("rk-fmt", f.key, "1797000900"))
	f.flush()
	if got := f.status("FMT1"); got != schedStatusRevealed {
		t.Fatalf("status = %s, want revealed", got)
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
