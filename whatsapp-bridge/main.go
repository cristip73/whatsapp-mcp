package main

import (
	"bytes"
	"context"
	cryptoRand "crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/draw"
	"image/gif"
	"image/jpeg"
	_ "image/png" // Allow decoding PNGs
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal"
	"github.com/nfnt/resize"
	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

// Package-level variable for storage path
var globalAbsStoragePath string

// Interface the REST API listens on. Loopback by default - the API is unauthenticated,
// so exposing it beyond this machine hands the WhatsApp account to anyone who can reach
// the port. Changed via the -bind flag.
var bindHost = "127.0.0.1"

// Shared secret for the REST API, loaded from -token-file. Empty = no authentication
// (the historical behaviour). On a machine with several macOS accounts loopback is
// shared by all of them, so without a token every local user can send messages as
// the linked account. With a token, every /api/ call needs "Authorization: Bearer <token>".
var apiToken string

// Pairing by phone number (instead of scanning a QR code). The REST handler hands the
// request to the pairing loop (pairing.go), which owns the websocket, and waits for the code.
// nil once the bridge started with a linked session.
var pairing *pairingController

// Database handler for storing message history
type MessageStore struct {
	db *sql.DB
}

// Initialize message store
func NewMessageStore(storagePath string) (*MessageStore, error) {
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(storagePath, 0755); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages
	dbFilePath := filepath.Join(storagePath, "messages.db")
	db, err := sql.Open("sqlite3", "file:"+dbFilePath+"?_foreign_keys=on")
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	// Create tables if they don't exist
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP
		);
		
		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);

		CREATE INDEX IF NOT EXISTS idx_messages_chat_timestamp ON messages(chat_jid, timestamp);
		CREATE INDEX IF NOT EXISTS idx_messages_sender ON messages(sender);
		CREATE INDEX IF NOT EXISTS idx_chats_name ON chats(name);

		CREATE TABLE IF NOT EXISTS message_edits (
			msg_id TEXT NOT NULL,
			chat_jid TEXT NOT NULL,
			edit_ts INTEGER NOT NULL,
			PRIMARY KEY (msg_id, chat_jid)
		);

		CREATE TABLE IF NOT EXISTS jid_mappings (
			lid_jid TEXT PRIMARY KEY,
			pn_jid TEXT NOT NULL UNIQUE,
			source TEXT DEFAULT 'event',
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	store := &MessageStore{db: db}
	if err := store.initScheduledTables(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create scheduled-message tables: %v", err)
	}
	return store, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// StoreLIDMapping persists a LID<->PN pair, cleaning stale mappings transactionally.
func (store *MessageStore) StoreLIDMapping(lidJID, pnJID, source string) error {
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tx.Exec("DELETE FROM jid_mappings WHERE pn_jid = ? AND lid_jid != ?", pnJID, lidJID)
	tx.Exec("DELETE FROM jid_mappings WHERE lid_jid = ? AND pn_jid != ?", lidJID, pnJID)
	_, err = tx.Exec(
		`INSERT INTO jid_mappings (lid_jid, pn_jid, source, updated_at)
		 VALUES (?, ?, ?, datetime('now'))
		 ON CONFLICT(lid_jid) DO UPDATE SET pn_jid = ?, source = ?, updated_at = datetime('now')`,
		lidJID, pnJID, source, pnJID, source,
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Store a chat in the database
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	_, err := store.db.Exec(
		"INSERT OR REPLACE INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
		jid, name, lastMessageTime,
	)
	return err
}

// Store a message in the database
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	_, err := store.db.Exec(
		`INSERT OR REPLACE INTO messages 
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length) 
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength,
	)
	return err
}

// bareUser strips the server and device parts of a JID ("111:4@lid" -> "111"). The sender
// column holds both shapes: history sync stores group senders as full JIDs, live messages as
// the user part only.
func bareUser(jid string) string {
	if i := strings.IndexByte(jid, '@'); i >= 0 {
		jid = jid[:i]
	}
	if i := strings.IndexAny(jid, ":."); i >= 0 {
		jid = jid[:i]
	}
	return jid
}

// jidNamespace returns "lid" or "pn" when the value says which kind of id it is, "" for a
// bare user (the sender column of live messages).
func jidNamespace(jid string) string {
	switch {
	case strings.HasSuffix(jid, "@"+types.HiddenUserServer):
		return "lid"
	case strings.HasSuffix(jid, "@"+types.DefaultUserServer):
		return "pn"
	}
	return ""
}

// sameUser reports whether two sender values (bare users or full JIDs) are the same person:
// equal user parts in the same namespace, or a LID and the phone number mapped to it in
// jid_mappings. Equal digits in different namespaces (a LID and a phone number) are two
// different people unless the mapping says otherwise.
func (store *MessageStore) sameUser(a, b string) bool {
	ua, ub := bareUser(a), bareUser(b)
	if ua == "" || ub == "" {
		return false
	}
	na, nb := jidNamespace(a), jidNamespace(b)
	if ua == ub && (na == "" || nb == "" || na == nb) {
		return true
	}
	// Rows written before 15 Dec 2026 may carry a device ("111:7@lid"); match both shapes.
	mapped := func(lid, pn string) bool {
		var one int
		return store.db.QueryRow(
			`SELECT 1 FROM jid_mappings WHERE (lid_jid = ? OR lid_jid LIKE ?) AND (pn_jid = ? OR pn_jid LIKE ?) LIMIT 1`,
			lid+"@lid", lid+":%@lid", pn+"@s.whatsapp.net", pn+":%@s.whatsapp.net",
		).Scan(&one) == nil
	}
	if (na == "" || na == "lid") && (nb == "" || nb == "pn") && mapped(ua, ub) {
		return true
	}
	return (na == "" || na == "pn") && (nb == "" || nb == "lid") && mapped(ub, ua)
}

// UpdateMessageContent replaces the text of a stored message after its sender edited it.
// The edit must come from whoever sent the original (anyone in a group can send an edit
// protocol message naming somebody else's message; WhatsApp clients drop those too). In a
// one-to-one chat the only other sender is the peer, so from_me is enough there.
// editTS (milliseconds) orders edits: one older than the edit already applied is dropped,
// as WhatsApp Web does, so a late or redelivered edit cannot bring back an older text.
// Returns the number of rows changed: 0 = unknown message, a different sender, or stale.
func (store *MessageStore) UpdateMessageContent(id, chatJID, sender string, isFromMe bool, content string, editTS int64) (int64, error) {
	var storedSender sql.NullString
	var storedFromMe bool
	err := store.db.QueryRow(
		`SELECT sender, is_from_me FROM messages WHERE id = ? AND chat_jid = ?`, id, chatJID,
	).Scan(&storedSender, &storedFromMe)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if storedFromMe != isFromMe {
		return 0, nil
	}
	// Only a one-to-one chat has a single possible other sender. Groups, status@broadcast
	// and anything else hold messages of several people under one chat.
	oneToOne := strings.HasSuffix(chatJID, "@"+types.DefaultUserServer) || strings.HasSuffix(chatJID, "@"+types.HiddenUserServer)
	if !isFromMe && !oneToOne && !store.sameUser(storedSender.String, sender) {
		return 0, nil
	}
	var lastEdit int64
	if err := store.db.QueryRow(
		`SELECT edit_ts FROM message_edits WHERE msg_id = ? AND chat_jid = ?`, id, chatJID,
	).Scan(&lastEdit); err != nil && err != sql.ErrNoRows {
		return 0, err
	}
	if editTS > 0 && lastEdit > editTS {
		return 0, nil
	}
	res, err := store.db.Exec(`UPDATE messages SET content = ? WHERE id = ? AND chat_jid = ?`, content, id, chatJID)
	if err != nil {
		return 0, err
	}
	if editTS > 0 {
		if _, err := store.db.Exec(
			`INSERT INTO message_edits (msg_id, chat_jid, edit_ts) VALUES (?, ?, ?)
			ON CONFLICT(msg_id, chat_jid) DO UPDATE SET edit_ts = excluded.edit_ts`, id, chatJID, editTS,
		); err != nil {
			return 0, err
		}
	}
	return res.RowsAffected()
}

// Delete a message from the local database (used after a revoke to clear the local copy)
func (store *MessageStore) DeleteMessageByID(id, chatJID string) error {
	_, err := store.db.Exec(
		`DELETE FROM messages WHERE id = ? AND chat_jid = ?`,
		id, chatJID,
	)
	return err
}

// Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	rows, err := store.db.Query(
		"SELECT sender, content, timestamp, is_from_me, media_type, filename FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
		chatJID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp
		messages = append(messages, msg)
	}

	return messages, nil
}

// Get all chats
func (store *MessageStore) GetChats() (map[string]time.Time, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]time.Time)
	for rows.Next() {
		var jid string
		var lastMessageTime time.Time
		err := rows.Scan(&jid, &lastMessageTime)
		if err != nil {
			return nil, err
		}
		chats[jid] = lastMessageTime
	}

	return chats, nil
}

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}

	// Try to get text content
	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	}

	// Business messages (WhatsApp Cloud API templates, interactive messages and the
	// replies to their buttons) keep their text in dedicated fields. Without this they
	// were dropped as "no text/media" (9 Oct 2026: templates from Kilostop's Cloud API
	// numbers never reached messages.db).
	if tmpl := msg.GetTemplateMessage(); tmpl != nil {
		if h := tmpl.GetHydratedTemplate(); h != nil {
			return hydratedTemplateText(h)
		}
		if h := tmpl.GetHydratedFourRowTemplate(); h != nil {
			return hydratedTemplateText(h)
		}
		return interactiveText(tmpl.GetInteractiveMessageTemplate())
	}
	if im := msg.GetInteractiveMessage(); im != nil {
		return interactiveText(im)
	}
	if b := msg.GetButtonsMessage(); b != nil {
		return joinNonEmpty(b.GetText(), b.GetContentText(), b.GetFooterText())
	}
	if l := msg.GetListMessage(); l != nil {
		return joinNonEmpty(l.GetTitle(), l.GetDescription())
	}
	if r := msg.GetTemplateButtonReplyMessage(); r != nil {
		return r.GetSelectedDisplayText()
	}
	if r := msg.GetButtonsResponseMessage(); r != nil {
		return r.GetSelectedDisplayText()
	}
	if r := msg.GetListResponseMessage(); r != nil {
		return r.GetTitle()
	}
	if r := msg.GetInteractiveResponseMessage(); r != nil {
		return r.GetBody().GetText()
	}

	// Captions of media. Until 15 Dec 2026 they were never stored: every image, video and
	// document row had an empty content.
	if m := msg.GetImageMessage(); m != nil {
		return m.GetCaption()
	}
	if m := msg.GetVideoMessage(); m != nil {
		return m.GetCaption()
	}
	if m := msg.GetDocumentMessage(); m != nil {
		return m.GetCaption()
	}

	return ""
}

// hydratedTemplateText renders a template as title, body, footer and one
// "[button]" line per button, skipping empty parts.
func hydratedTemplateText(h *waProto.TemplateMessage_HydratedFourRowTemplate) string {
	parts := []string{h.GetHydratedTitleText(), h.GetHydratedContentText(), h.GetHydratedFooterText()}
	for _, btn := range h.GetHydratedButtons() {
		label := ""
		switch {
		case btn.GetQuickReplyButton() != nil:
			label = btn.GetQuickReplyButton().GetDisplayText()
		case btn.GetUrlButton() != nil:
			label = joinWith(" ", btn.GetUrlButton().GetDisplayText(), btn.GetUrlButton().GetURL())
		case btn.GetCallButton() != nil:
			label = btn.GetCallButton().GetDisplayText()
		}
		if label != "" {
			parts = append(parts, "["+label+"]")
		}
	}
	return joinNonEmpty(parts...)
}

func interactiveText(im *waProto.InteractiveMessage) string {
	if im == nil {
		return ""
	}
	return joinNonEmpty(im.GetHeader().GetTitle(), im.GetBody().GetText(), im.GetFooter().GetText())
}

func joinNonEmpty(parts ...string) string {
	return joinWith("\n", parts...)
}

func joinWith(sep string, parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, sep)
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	MediaPath string `json:"media_path,omitempty"`
}

// gifInfo is what WhatsApp shows before a GIF is downloaded: size, length and a
// small first-frame JPEG (72 px on the long side, like mautrix-whatsapp). Without
// the thumbnail the bubble stays blank until the video arrives.
type gifInfo struct {
	Width, Height, Seconds uint32
	Thumbnail              []byte
}

func readGifMeta(gifPath string) gifInfo {
	var info gifInfo
	f, err := os.Open(gifPath)
	if err != nil {
		return info
	}
	defer f.Close()
	g, err := gif.DecodeAll(f)
	if err != nil || len(g.Image) == 0 {
		return info
	}
	info.Width = uint32(g.Config.Width)
	info.Height = uint32(g.Config.Height)
	total := 0
	for _, d := range g.Delay {
		total += d // hundredths of a second
	}
	info.Seconds = uint32((total + 99) / 100)
	first := image.NewRGBA(image.Rect(0, 0, g.Config.Width, g.Config.Height))
	draw.Draw(first, first.Bounds(), g.Image[0], g.Image[0].Bounds().Min, draw.Over)
	var tw, th uint
	if g.Config.Width >= g.Config.Height {
		tw = 72
	} else {
		th = 72
	}
	thumb := resize.Resize(tw, th, first, resize.Lanczos3)
	var buf bytes.Buffer
	if jpeg.Encode(&buf, thumb, &jpeg.Options{Quality: 80}) == nil {
		info.Thumbnail = buf.Bytes()
	}
	return info
}

// gifToMP4 converts a GIF to a small H.264 MP4 that WhatsApp accepts as a GIF
// (even dimensions, yuv420p, no audio). ffmpeg is looked up by absolute path first
// because launchd gives the bridge a minimal PATH.
func gifToMP4(gifPath string) (string, error) {
	ffmpeg := ""
	for _, c := range []string{"/opt/homebrew/bin/ffmpeg", "/usr/local/bin/ffmpeg"} {
		if _, err := os.Stat(c); err == nil {
			ffmpeg = c
			break
		}
	}
	if ffmpeg == "" {
		p, err := exec.LookPath("ffmpeg")
		if err != nil {
			return "", fmt.Errorf("ffmpeg not found")
		}
		ffmpeg = p
	}
	out, err := os.CreateTemp("", "wa-gif-*.mp4")
	if err != nil {
		return "", err
	}
	outPath := out.Name()
	out.Close()
	cmd := exec.Command(ffmpeg, "-v", "error", "-y", "-i", gifPath,
		"-movflags", "+faststart", "-pix_fmt", "yuv420p",
		"-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2",
		"-c:v", "libx264", "-profile:v", "baseline", "-level", "3.1", "-crf", "20", "-an", outPath)
	if b, err := cmd.CombinedOutput(); err != nil {
		os.Remove(outPath)
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(string(b)))
	}
	return outPath, nil
}

// Function to send a WhatsApp message
func sendWhatsAppMessage(client *whatsmeow.Client, messageStore *MessageStore, recipient string, message string, mediaPath string) (bool, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}

	// Create JID for recipient
	var recipientJID types.JID
	var err error

	// Check if recipient is a JID
	isJID := strings.Contains(recipient, "@")

	if isJID {
		// Parse the JID string
		recipientJID, err = types.ParseJID(recipient)
		if err != nil {
			return false, fmt.Sprintf("Error parsing JID: %v", err)
		}
	} else {
		// Create JID from phone number
		recipientJID = types.JID{
			User:   recipient,
			Server: "s.whatsapp.net", // For personal chats
		}
	}

	msg := &waProto.Message{}

	// Check if we have media to send
	isGif := false
	var gifMeta gifInfo
	if mediaPath != "" {
		// A .gif goes out the way WhatsApp's own GIFs do: an MP4 with gifPlayback,
		// which plays muted and loops in the chat. Sent as an image it would stay still.
		if strings.EqualFold(filepath.Ext(mediaPath), ".gif") {
			gifMeta = readGifMeta(mediaPath)
			mp4Path, convErr := gifToMP4(mediaPath)
			if convErr != nil {
				fmt.Printf("GIF to MP4 failed, sending as image: %v\n", convErr)
			} else {
				defer os.Remove(mp4Path)
				mediaPath = mp4Path
				isGif = true
			}
		}

		// Read media file
		mediaData, err := os.ReadFile(mediaPath)
		if err != nil {
			return false, fmt.Sprintf("Error reading media file: %v", err)
		}

		// Get file base name (without path)
		fileName := filepath.Base(mediaPath)

		// Determine media type and mime type based on file extension
		fileExt := strings.ToLower(filepath.Ext(mediaPath))
		if fileExt != "" && fileExt[0] == '.' {
			fileExt = fileExt[1:] // Remove the leading dot
		}

		var mediaType whatsmeow.MediaType
		var mimeType string

		// Handle different media types with correct MIME types
		switch fileExt {
		// Image types
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		// Audio types
		case "ogg":
			mediaType = whatsmeow.MediaAudio
			mimeType = "audio/ogg; codecs=opus"

		// Video types
		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		// Document types with specific MIME types
		case "pdf":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/pdf"
		case "doc":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/msword"
		case "docx":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
		case "xls":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/vnd.ms-excel"
		case "xlsx":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
		case "ppt":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/vnd.ms-powerpoint"
		case "pptx":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
		case "txt":
			mediaType = whatsmeow.MediaDocument
			mimeType = "text/plain"
		case "csv":
			mediaType = whatsmeow.MediaDocument
			mimeType = "text/csv"

		// Document types (for any other file type)
		default:
			mediaType = whatsmeow.MediaDocument
			// Try to detect MIME type from content
			detectedType := http.DetectContentType(mediaData)
			if strings.HasPrefix(detectedType, "application/octet-stream") && fileExt != "" {
				// If detection fails and we have an extension, use a generic but appropriate fallback
				mimeType = "application/" + fileExt
			} else {
				mimeType = detectedType
			}
		}

		// Upload media to WhatsApp servers
		resp, err := client.Upload(context.Background(), mediaData, mediaType)
		if err != nil {
			return false, fmt.Sprintf("Error uploading media: %v", err)
		}

		fmt.Println("Media uploaded", resp)

		// Create the appropriate message type based on media type
		switch mediaType {
		case whatsmeow.MediaImage:
			msg.ImageMessage = &waProto.ImageMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaAudio:
			// Handle ogg audio files
			var seconds uint32 = 30 // Default fallback
			var waveform []byte = nil

			// Try to analyze the ogg file
			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(mediaData)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					return false, fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err)
				}
			} else {
				fmt.Printf("Not an Ogg Opus file: %s\n", mimeType)
			}

			msg.AudioMessage = &waProto.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
			}
		case whatsmeow.MediaVideo:
			msg.VideoMessage = &waProto.VideoMessage{
				Caption:       proto.String(message),
				GifPlayback:   proto.Bool(isGif),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				// Per-64KB MACs that let the receiver start playing before the whole file
				// is downloaded. whatsmeow computes it for MediaVideo uploads (since #1303).
				StreamingSidecar: resp.StreamingSidecar,
			}
			if isGif && gifMeta.Width > 0 {
				msg.VideoMessage.Width = proto.Uint32(gifMeta.Width)
				msg.VideoMessage.Height = proto.Uint32(gifMeta.Height)
				msg.VideoMessage.Seconds = proto.Uint32(gifMeta.Seconds)
				msg.VideoMessage.JPEGThumbnail = gifMeta.Thumbnail
				msg.VideoMessage.GifAttribution = waProto.VideoMessage_NONE.Enum()
			}
		case whatsmeow.MediaDocument:
			msg.DocumentMessage = &waProto.DocumentMessage{
				Title:         proto.String(fileName),
				FileName:      proto.String(fileName),
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		}
	} else {
		msg.Conversation = proto.String(message)
	}

	// Send message
	respInfo, err := client.SendMessage(context.Background(), recipientJID, msg)

	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err)
	}

	// Store sent message
	messageID := respInfo.ID
	if messageID == "" {
		messageID = whatsmeow.GenerateMessageID()
	}
	chatJID := recipientJID.String()
	sender := ""
	if client.Store != nil && client.Store.ID != nil {
		sender = client.Store.ID.User
	}
	timestamp := time.Now() // Use current time for sent messages

	// Determine media type and filename for storage
	var storeMediaType, storeFilename string
	var storeURL string
	var storeMediaKey, storeFileSHA256, storeFileEncSHA256 []byte
	var storeFileLength uint64

	if mediaPath != "" {
		// This is a media message, extract info from the constructed `msg`
		storeFilename = filepath.Base(mediaPath)
		// Eliminat accesul la respInfo.Resp, folosim doar msg pentru extragere info
		if msg.ImageMessage != nil {
			storeMediaType = "image"
			if msg.ImageMessage.URL != nil {
				storeURL = *msg.ImageMessage.URL
			}
			storeMediaKey = msg.ImageMessage.MediaKey
			storeFileSHA256 = msg.ImageMessage.FileSHA256
			storeFileEncSHA256 = msg.ImageMessage.FileEncSHA256
			if msg.ImageMessage.FileLength != nil {
				storeFileLength = *msg.ImageMessage.FileLength
			}
		} else if msg.VideoMessage != nil {
			storeMediaType = "video"
			if msg.VideoMessage.URL != nil {
				storeURL = *msg.VideoMessage.URL
			}
			storeMediaKey = msg.VideoMessage.MediaKey
			storeFileSHA256 = msg.VideoMessage.FileSHA256
			storeFileEncSHA256 = msg.VideoMessage.FileEncSHA256
			if msg.VideoMessage.FileLength != nil {
				storeFileLength = *msg.VideoMessage.FileLength
			}
		} else if msg.AudioMessage != nil {
			storeMediaType = "audio"
			if msg.AudioMessage.URL != nil {
				storeURL = *msg.AudioMessage.URL
			}
			storeMediaKey = msg.AudioMessage.MediaKey
			storeFileSHA256 = msg.AudioMessage.FileSHA256
			storeFileEncSHA256 = msg.AudioMessage.FileEncSHA256
			if msg.AudioMessage.FileLength != nil {
				storeFileLength = *msg.AudioMessage.FileLength
			}
		} else if msg.DocumentMessage != nil {
			storeMediaType = "document"
			if msg.DocumentMessage.URL != nil {
				storeURL = *msg.DocumentMessage.URL
			}
			storeMediaKey = msg.DocumentMessage.MediaKey
			storeFileSHA256 = msg.DocumentMessage.FileSHA256
			storeFileEncSHA256 = msg.DocumentMessage.FileEncSHA256
			if msg.DocumentMessage.FileLength != nil {
				storeFileLength = *msg.DocumentMessage.FileLength
			}
			if msg.DocumentMessage.FileName != nil {
				storeFilename = *msg.DocumentMessage.FileName
			}
		}
	}

	err = messageStore.StoreMessage(
		messageID,
		chatJID,
		sender,
		message, // This is the caption or text message
		timestamp,
		true, // IsFromMe
		storeMediaType,
		storeFilename,
		storeURL,
		storeMediaKey,
		storeFileSHA256,
		storeFileEncSHA256,
		storeFileLength,
	)
	if err != nil {
		// Log error but don't fail the send operation
		fmt.Printf("Error storing sent message: %v\n", err)
	}

	return true, fmt.Sprintf("Message sent to %s (ID: %s)", recipient, messageID)
}

// parsePhoneOrJID converts either a phone number or full JID string to a types.JID
func parsePhoneOrJID(id string) (types.JID, error) {
	if strings.Contains(id, "@") {
		return types.ParseJID(id)
	}
	return types.JID{User: id, Server: "s.whatsapp.net"}, nil
}

// createGroup creates a new WhatsApp group with the given name and participants
func createGroup(client *whatsmeow.Client, name string, participants []string) (bool, string, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp", ""
	}

	var partJIDs []types.JID
	for _, p := range participants {
		jid, err := parsePhoneOrJID(p)
		if err != nil {
			return false, fmt.Sprintf("invalid participant %s: %v", p, err), ""
		}
		partJIDs = append(partJIDs, jid)
	}

	req := whatsmeow.ReqCreateGroup{
		Name:         name,
		Participants: partJIDs,
	}
	groupInfo, err := client.CreateGroup(context.Background(), req)
	if err != nil {
		return false, fmt.Sprintf("failed to create group: %v", err), ""
	}
	return true, "group created", groupInfo.JID.String()
}

// joinGroupWithLink joins a group using an invite link
func joinGroupWithLink(client *whatsmeow.Client, link string) (bool, string, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp", ""
	}
	jid, err := client.JoinGroupWithLink(context.Background(), link)
	if err != nil {
		return false, fmt.Sprintf("failed to join group: %v", err), ""
	}
	return true, "joined group", jid.String()
}

// leaveGroup leaves the specified group
func leaveGroup(client *whatsmeow.Client, groupJID string) (bool, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return false, fmt.Sprintf("invalid group JID: %v", err)
	}
	err = client.LeaveGroup(context.Background(), jid)
	if err != nil {
		return false, fmt.Sprintf("failed to leave group: %v", err)
	}
	return true, "left group"
}

// updateGroupParticipants adds/removes/promotes/demotes participants
func updateGroupParticipants(client *whatsmeow.Client, groupJID, action string, participants []string) (bool, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return false, fmt.Sprintf("invalid group JID: %v", err)
	}
	var partJIDs []types.JID
	for _, p := range participants {
		pj, err := parsePhoneOrJID(p)
		if err != nil {
			return false, fmt.Sprintf("invalid participant %s: %v", p, err)
		}
		partJIDs = append(partJIDs, pj)
	}

	var change whatsmeow.ParticipantChange
	switch strings.ToLower(action) {
	case "add":
		change = whatsmeow.ParticipantChangeAdd
	case "remove":
		change = whatsmeow.ParticipantChangeRemove
	case "promote":
		change = whatsmeow.ParticipantChangePromote
	case "demote":
		change = whatsmeow.ParticipantChangeDemote
	default:
		return false, "invalid action"
	}

	_, err = client.UpdateGroupParticipants(context.Background(), jid, partJIDs, change)
	if err != nil {
		return false, fmt.Sprintf("failed to update participants: %v", err)
	}
	return true, "participants updated"
}

// setGroupName changes the group name
func setGroupName(client *whatsmeow.Client, groupJID, name string) (bool, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return false, fmt.Sprintf("invalid group JID: %v", err)
	}
	err = client.SetGroupName(context.Background(), jid, name)
	if err != nil {
		return false, fmt.Sprintf("failed to set group name: %v", err)
	}
	return true, "name updated"
}

// setGroupPhoto sets the group profile picture
func setGroupPhoto(client *whatsmeow.Client, groupJID, path string) (bool, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return false, fmt.Sprintf("invalid group JID: %v", err)
	}

	// 1. Read Image File
	originalData, err := os.ReadFile(path)
	if err != nil {
		return false, fmt.Sprintf("failed to read image file %s: %v", path, err)
	}

	// 2. Decode Image
	img, _, err := image.Decode(bytes.NewReader(originalData))
	if err != nil {
		return false, fmt.Sprintf("failed to decode image %s: %v", path, err)
	}

	// 3. Center Crop Logic
	bounds := img.Bounds()
	origWidth := bounds.Dx()
	origHeight := bounds.Dy()
	var cropSize int
	if origWidth < origHeight {
		cropSize = origWidth
	} else {
		cropSize = origHeight
	}
	cropX := (origWidth - cropSize) / 2
	cropY := (origHeight - cropSize) / 2

	// Create a new NRGBA image for the cropped result
	// Using draw.Draw for compatibility as discussed
	croppedImg := image.NewNRGBA(image.Rect(0, 0, cropSize, cropSize))
	draw.Draw(croppedImg, croppedImg.Bounds(), img, image.Pt(cropX, cropY), draw.Src)

	// 4. Resize Image
	resizedImg := resize.Resize(640, 640, croppedImg, resize.Lanczos3)

	// 5. Encode to JPG
	var buf bytes.Buffer
	err = jpeg.Encode(&buf, resizedImg, &jpeg.Options{Quality: 85})
	if err != nil {
		return false, fmt.Sprintf("failed to encode processed image to JPG: %v", err)
	}
	processedData := buf.Bytes()

	// 6. Call client.SetGroupPhoto
	_, err = client.SetGroupPhoto(context.Background(), jid, processedData)
	if err != nil {
		return false, fmt.Sprintf("failed to set group photo using processed image: %v", err)
	}

	return true, "photo updated successfully after processing"
}

func getContactGroups(client *whatsmeow.Client, contactJID string) (bool, string, []GroupResult) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp", nil
	}

	targetJID, err := parsePhoneOrJID(contactJID)
	if err != nil {
		return false, fmt.Sprintf("invalid JID: %v", err), nil
	}
	targetPhone := targetJID.User

	groups, err := client.GetJoinedGroups(context.Background())
	if err != nil {
		return false, fmt.Sprintf("failed to get joined groups: %v", err), nil
	}

	var result []GroupResult
	for _, group := range groups {
		for _, participant := range group.Participants {
			if participant.JID.User == targetPhone ||
				participant.PhoneNumber.User == targetPhone ||
				participant.LID.User == targetPhone {
				result = append(result, GroupResult{
					JID:              group.JID.String(),
					Name:             group.Name,
					ParticipantCount: len(group.Participants),
				})
				break
			}
		}
	}

	return true, fmt.Sprintf("found %d common groups", len(result)), result
}

func getGroupInfo(client *whatsmeow.Client, groupJID string) (bool, string, *GroupInfoData) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp", nil
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return false, fmt.Sprintf("invalid group JID: %v", err), nil
	}
	groupInfo, err := client.GetGroupInfo(context.Background(), jid)
	if err != nil {
		return false, fmt.Sprintf("failed to get group info: %v", err), nil
	}
	var participants []ParticipantInfo
	for _, p := range groupInfo.Participants {
		participants = append(participants, ParticipantInfo{
			JID:     p.JID.String(),
			Phone:   p.JID.User,
			Name:    p.DisplayName,
			IsAdmin: p.IsAdmin || p.IsSuperAdmin,
		})
	}
	data := &GroupInfoData{
		JID:          groupInfo.JID.String(),
		Name:         groupInfo.Name,
		Topic:        groupInfo.Topic,
		Announce:     groupInfo.IsAnnounce,
		Locked:       groupInfo.IsLocked,
		Participants: participants,
	}
	return true, fmt.Sprintf("group info for %s", groupInfo.Name), data
}

func getGroupInviteLink(client *whatsmeow.Client, groupJID string, reset bool) (bool, string, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp", ""
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return false, fmt.Sprintf("invalid group JID: %v", err), ""
	}
	link, err := client.GetGroupInviteLink(context.Background(), jid, reset)
	if err != nil {
		return false, fmt.Sprintf("failed to get invite link: %v", err), ""
	}
	return true, "invite link retrieved", link
}

func setGroupTopic(client *whatsmeow.Client, groupJID, topic string) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return false, fmt.Sprintf("invalid group JID: %v", err)
	}
	err = client.SetGroupDescription(context.Background(), jid, topic)
	if err != nil {
		return false, fmt.Sprintf("failed to set group topic: %v", err)
	}
	return true, "topic updated"
}

func setGroupAnnounce(client *whatsmeow.Client, groupJID string, announce bool) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return false, fmt.Sprintf("invalid group JID: %v", err)
	}
	err = client.SetGroupAnnounce(context.Background(), jid, announce)
	if err != nil {
		return false, fmt.Sprintf("failed to set announce: %v", err)
	}
	return true, "announce setting updated"
}

func setGroupLocked(client *whatsmeow.Client, groupJID string, locked bool) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return false, fmt.Sprintf("invalid group JID: %v", err)
	}
	err = client.SetGroupLocked(context.Background(), jid, locked)
	if err != nil {
		return false, fmt.Sprintf("failed to set locked: %v", err)
	}
	return true, "locked setting updated"
}

func setGroupJoinApproval(client *whatsmeow.Client, groupJID string, mode bool) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return false, fmt.Sprintf("invalid group JID: %v", err)
	}
	err = client.SetGroupJoinApprovalMode(context.Background(), jid, mode)
	if err != nil {
		return false, fmt.Sprintf("failed to set join approval: %v", err)
	}
	return true, "join approval setting updated"
}

func isOnWhatsApp(client *whatsmeow.Client, phones []string) (bool, string, []IsOnWhatsAppResult) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp", nil
	}
	resp, err := client.IsOnWhatsApp(context.Background(), phones)
	if err != nil {
		return false, fmt.Sprintf("failed to check numbers: %v", err), nil
	}
	var results []IsOnWhatsAppResult
	for _, r := range resp {
		result := IsOnWhatsAppResult{
			Phone:        r.Query,
			IsOnWhatsApp: r.IsIn,
		}
		if r.IsIn {
			result.JID = r.JID.String()
		}
		results = append(results, result)
	}
	return true, fmt.Sprintf("checked %d numbers", len(results)), results
}

func sendReaction(client *whatsmeow.Client, chatJID, senderJID, messageID, reaction string) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return false, fmt.Sprintf("invalid chat JID: %v", err)
	}
	var sender types.JID
	if senderJID == "" || senderJID == "me" {
		sender = *client.Store.ID
	} else {
		sender, err = parsePhoneOrJID(senderJID)
		if err != nil {
			return false, fmt.Sprintf("invalid sender JID: %v", err)
		}
	}
	msg := client.BuildReaction(chat, sender, messageID, reaction)
	_, err = client.SendMessage(context.Background(), chat, msg)
	if err != nil {
		return false, fmt.Sprintf("failed to send reaction: %v", err)
	}
	return true, "reaction sent"
}

func editMessage(client *whatsmeow.Client, chatJID, messageID, newText string) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return false, fmt.Sprintf("invalid chat JID: %v", err)
	}
	newContent := &waProto.Message{Conversation: proto.String(newText)}
	msg := client.BuildEdit(chat, messageID, newContent)
	_, err = client.SendMessage(context.Background(), chat, msg)
	if err != nil {
		return false, fmt.Sprintf("failed to edit message: %v", err)
	}
	return true, "message edited"
}

func deleteMessage(client *whatsmeow.Client, messageStore *MessageStore, chatJID, senderJID, messageID string) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return false, fmt.Sprintf("invalid chat JID: %v", err)
	}
	var sender types.JID
	if senderJID == "" || senderJID == "me" {
		sender = *client.Store.ID
	} else {
		sender, err = parsePhoneOrJID(senderJID)
		if err != nil {
			return false, fmt.Sprintf("invalid sender JID: %v", err)
		}
	}
	msg := client.BuildRevoke(chat, sender, messageID)
	_, err = client.SendMessage(context.Background(), chat, msg)
	if err != nil {
		return false, fmt.Sprintf("failed to delete message: %v", err)
	}
	// Revoke succeeded on WhatsApp - also drop the local copy so the text doesn't persist in the DB
	if delErr := messageStore.DeleteMessageByID(messageID, chatJID); delErr != nil {
		fmt.Printf("Warning: revoke sent but failed to delete local copy of %s: %v\n", messageID, delErr)
	}
	return true, "message deleted"
}

func markRead(client *whatsmeow.Client, chatJID, senderJID string, messageIDs []string) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return false, fmt.Sprintf("invalid chat JID: %v", err)
	}
	sender, err := parsePhoneOrJID(senderJID)
	if err != nil {
		return false, fmt.Sprintf("invalid sender JID: %v", err)
	}
	ids := make([]types.MessageID, len(messageIDs))
	for i, id := range messageIDs {
		ids[i] = id
	}
	err = client.MarkRead(context.Background(), ids, time.Now(), chat, sender)
	if err != nil {
		return false, fmt.Sprintf("failed to mark read: %v", err)
	}
	return true, fmt.Sprintf("marked %d messages as read", len(ids))
}

func createPoll(client *whatsmeow.Client, chatJID, question string, options []string, maxSelections int) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return false, fmt.Sprintf("invalid chat JID: %v", err)
	}
	var pollOptions []*waProto.PollCreationMessage_Option
	for _, opt := range options {
		optName := opt
		pollOptions = append(pollOptions, &waProto.PollCreationMessage_Option{
			OptionName: &optName,
		})
	}
	msgSecret := make([]byte, 32)
	_, err = cryptoRand.Read(msgSecret)
	if err != nil {
		return false, fmt.Sprintf("failed to generate message secret: %v", err)
	}
	if maxSelections < 0 || maxSelections > len(options) {
		maxSelections = 0
	}
	maxSel := uint32(maxSelections)
	pollMsg := &waProto.PollCreationMessage{
		Name:                   &question,
		Options:                pollOptions,
		SelectableOptionsCount: &maxSel,
	}
	msg := &waProto.Message{
		PollCreationMessage: pollMsg,
		MessageContextInfo: &waProto.MessageContextInfo{
			MessageSecret: msgSecret,
		},
	}
	resp, err := client.SendMessage(context.Background(), chat, msg)
	if err != nil {
		return false, fmt.Sprintf("failed to create poll: %v", err)
	}
	return true, fmt.Sprintf("poll created (ID: %s)", resp.ID)
}

func sendReply(client *whatsmeow.Client, chatJID, quotedMessageID, quotedSenderJID, message, quotedContent string) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return false, fmt.Sprintf("invalid chat JID: %v", err)
	}
	msg := &waProto.Message{
		ExtendedTextMessage: &waProto.ExtendedTextMessage{
			Text: proto.String(message),
			ContextInfo: &waProto.ContextInfo{
				StanzaID:      proto.String(quotedMessageID),
				Participant:   proto.String(quotedSenderJID),
				QuotedMessage: &waProto.Message{Conversation: proto.String(quotedContent)},
			},
		},
	}
	resp, err := client.SendMessage(context.Background(), chat, msg)
	if err != nil {
		return false, fmt.Sprintf("failed to send reply: %v", err)
	}
	return true, fmt.Sprintf("reply sent (ID: %s)", resp.ID)
}

func sendPresence(client *whatsmeow.Client, presence string) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	var p types.Presence
	switch strings.ToLower(presence) {
	case "available":
		p = types.PresenceAvailable
	case "unavailable":
		p = types.PresenceUnavailable
	default:
		return false, fmt.Sprintf("invalid presence: %s (use 'available' or 'unavailable')", presence)
	}
	err := client.SendPresence(context.Background(), p)
	if err != nil {
		return false, fmt.Sprintf("failed to send presence: %v", err)
	}
	return true, fmt.Sprintf("presence set to %s", presence)
}

func setStatusMessage(client *whatsmeow.Client, message string) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	err := client.SetStatusMessage(context.Background(), types.SetStatusInput{Text: &message})
	if err != nil {
		return false, fmt.Sprintf("failed to set status message: %v", err)
	}
	return true, "status message updated"
}

func createNewsletter(client *whatsmeow.Client, name, description string) (bool, string, string, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp", "", ""
	}
	params := whatsmeow.CreateNewsletterParams{
		Name:        name,
		Description: description,
	}
	meta, err := client.CreateNewsletter(context.Background(), params)
	if err != nil {
		return false, fmt.Sprintf("failed to create newsletter: %v", err), "", ""
	}
	return true, "newsletter created", meta.ID.String(), meta.ThreadMeta.Name.Text
}

func getNewsletters(client *whatsmeow.Client) (bool, string, []NewsletterInfo) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp", nil
	}
	newsletters, err := client.GetSubscribedNewsletters(context.Background())
	if err != nil {
		return false, fmt.Sprintf("failed to get newsletters: %v", err), nil
	}
	var result []NewsletterInfo
	for _, n := range newsletters {
		result = append(result, NewsletterInfo{
			JID:         n.ID.String(),
			Name:        n.ThreadMeta.Name.Text,
			Description: n.ThreadMeta.Description.Text,
		})
	}
	return true, fmt.Sprintf("found %d newsletters", len(result)), result
}

func newsletterSend(client *whatsmeow.Client, newsletterJID, message string) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	jid, err := types.ParseJID(newsletterJID)
	if err != nil {
		return false, fmt.Sprintf("invalid newsletter JID: %v", err)
	}
	msg := &waProto.Message{Conversation: proto.String(message)}
	_, err = client.SendMessage(context.Background(), jid, msg)
	if err != nil {
		return false, fmt.Sprintf("failed to send newsletter message: %v", err)
	}
	return true, "newsletter message sent"
}

func sendStatus(client *whatsmeow.Client, message string) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	msg := &waProto.Message{Conversation: proto.String(message)}
	_, err := client.SendMessage(context.Background(), types.StatusBroadcastJID, msg)
	if err != nil {
		return false, fmt.Sprintf("failed to send status: %v", err)
	}
	return true, "status posted"
}

func linkGroup(client *whatsmeow.Client, parentJID, childJID string) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	parent, err := types.ParseJID(parentJID)
	if err != nil {
		return false, fmt.Sprintf("invalid parent JID: %v", err)
	}
	child, err := types.ParseJID(childJID)
	if err != nil {
		return false, fmt.Sprintf("invalid child JID: %v", err)
	}
	err = client.LinkGroup(context.Background(), parent, child)
	if err != nil {
		return false, fmt.Sprintf("failed to link group: %v", err)
	}
	return true, "group linked"
}

func unlinkGroup(client *whatsmeow.Client, parentJID, childJID string) (bool, string) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp"
	}
	parent, err := types.ParseJID(parentJID)
	if err != nil {
		return false, fmt.Sprintf("invalid parent JID: %v", err)
	}
	child, err := types.ParseJID(childJID)
	if err != nil {
		return false, fmt.Sprintf("invalid child JID: %v", err)
	}
	err = client.UnlinkGroup(context.Background(), parent, child)
	if err != nil {
		return false, fmt.Sprintf("failed to unlink group: %v", err)
	}
	return true, "group unlinked"
}

func getSubGroups(client *whatsmeow.Client, communityJID string) (bool, string, []SubGroupInfo) {
	if !client.IsConnected() {
		return false, "not connected to WhatsApp", nil
	}
	jid, err := types.ParseJID(communityJID)
	if err != nil {
		return false, fmt.Sprintf("invalid community JID: %v", err), nil
	}
	groups, err := client.GetSubGroups(context.Background(), jid)
	if err != nil {
		return false, fmt.Sprintf("failed to get sub groups: %v", err), nil
	}
	var result []SubGroupInfo
	for _, g := range groups {
		name := g.JID.String()
		groupInfo, err := client.GetGroupInfo(context.Background(), g.JID)
		if err == nil && groupInfo.Name != "" {
			name = groupInfo.Name
		}
		result = append(result, SubGroupInfo{
			JID:  g.JID.String(),
			Name: name,
		})
	}
	return true, fmt.Sprintf("found %d sub groups", len(result)), result
}

// Extract media info from a message
func extractMediaInfo(msg *waProto.Message, messageID string) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", nil, nil, nil, 0
	}

	ts := time.Now().Format("20060102_150405")
	// Use messageID for unique filenames; fallback to nanoseconds if empty
	suffix := ts
	if messageID != "" {
		suffix = ts + "_" + messageID
	} else {
		suffix = ts + "_" + fmt.Sprintf("%d", time.Now().UnixNano())
	}

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + suffix + ".jpg",
			img.GetURL(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + suffix + ".mp4",
			vid.GetURL(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + suffix + ".ogg",
			aud.GetURL(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := doc.GetFileName()
		if filename == "" {
			filename = "document_" + suffix
		}
		return "document", filename,
			doc.GetURL(), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	// Check for sticker message
	if sticker := msg.GetStickerMessage(); sticker != nil {
		return "sticker", "sticker_" + suffix + ".webp",
			sticker.GetURL(), sticker.GetMediaKey(), sticker.GetFileSHA256(), sticker.GetFileEncSHA256(), sticker.GetFileLength()
	}

	return "", "", "", nil, nil, nil, 0
}

// Handle regular incoming messages with media support
func storeLIDMappingsFromEvent(client *whatsmeow.Client, store *MessageStore, src types.MessageSource, logger waLog.Logger) {
	pairs := [][2]types.JID{
		{src.Chat, src.RecipientAlt},
		{src.Sender, src.SenderAlt},
	}
	for _, pair := range pairs {
		a, b := pair[0], pair[1]
		if a.IsEmpty() || b.IsEmpty() {
			continue
		}
		var lid, pn types.JID
		if a.Server == types.HiddenUserServer && b.Server == types.DefaultUserServer {
			lid, pn = a, b
		} else if b.Server == types.HiddenUserServer && a.Server == types.DefaultUserServer {
			lid, pn = b, a
		} else {
			continue
		}
		if err := store.StoreLIDMapping(lid.ToNonAD().String(), pn.ToNonAD().String(), "event_alt"); err != nil {
			logger.Warnf("LID mapping from event alt %s -> %s: %v", lid, pn, err)
		}
	}

	if src.Chat.Server == types.HiddenUserServer {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		pn, err := client.Store.LIDs.GetPNForLID(ctx, src.Chat)
		if err == nil && !pn.IsEmpty() && pn.Server == types.DefaultUserServer {
			store.StoreLIDMapping(src.Chat.String(), pn.String(), "store_lids")
		}
	}
}

// handleMessage receives every events.Message. It deals with the two envelopes that hide the
// real message (scheduled = sealed until a key arrives; secret-encrypted = the newer form of
// edits) and hands everything else to processMessage.
func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, sched *scheduledHandler, msg *events.Message, logger waLog.Logger) {
	// Scheduled message: keep the sealed payload now, store the message when its key arrives.
	if sched != nil && sched.messageArrived(msg) {
		storeLIDMappingsFromEvent(client, messageStore, msg.Info.MessageSource, logger)
		return
	}

	// Secret-encrypted message (edits of messages, polls and events, encrypted with the
	// original message's secret). Until 15 Dec 2026 these were skipped as "no text/media".
	if enc := msg.Message.GetSecretEncryptedMessage(); enc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		decrypted, err := client.DecryptSecretEncryptedMessage(ctx, msg)
		cancel()
		if err != nil {
			logger.Warnf("Secret-encrypted message %s in %s (type=%s, target=%s) not decrypted: %v",
				msg.Info.ID, msg.Info.Chat.String(), enc.GetSecretEncType(), enc.GetTargetMessageKey().GetID(), err)
			return
		}
		msg.RawMessage = decrypted
		msg.UnwrapRaw()
	}

	// The sender took back a scheduled message: MESSAGE_UNSCHEDULE is what WhatsApp sends
	// (WAWebGenerateProtocolUnscheduleMessageProto). It names the sealed message by its key.
	if pm := msg.Message.GetProtocolMessage(); pm != nil && pm.GetType() == waE2E.ProtocolMessage_MESSAGE_UNSCHEDULE {
		if sched != nil && pm.GetKey().GetID() != "" {
			// The event may be the first to tell us this sender's LID <-> phone pair.
			storeLIDMappingsFromEvent(client, messageStore, msg.Info.MessageSource, logger)
			sched.cancelled(pm.GetKey().GetID(), msg.Info.Chat.String(), msg.Info.Sender.String(), msg.Info.IsFromMe, true)
		}
		return
	}

	// An edit of a scheduled message that is being revealed right now, or whose reveal is
	// queued: let it finish, otherwise the edit finds no row and the original text is
	// stored after it.
	if pm := msg.Message.GetProtocolMessage(); sched != nil && pm != nil && pm.GetType() == waProto.ProtocolMessage_MESSAGE_EDIT {
		sched.waitForReveal(pm.GetKey().GetID(), msg.Info.Chat.String())
		// Still sealed (its key has not come yet): keep the edit for the reveal.
		if sched.holdEdit(msg) {
			storeLIDMappingsFromEvent(client, messageStore, msg.Info.MessageSource, logger)
			return
		}
	}

	_, _ = processMessage(client, messageStore, msg, logger)

	// A plain revoke naming a scheduled message: same outcome. Runs after processMessage
	// (which deleted any stored copy) and waits for a reveal in progress, so a reveal
	// that was mid-way, or is still queued, cannot put the message back. No sender check,
	// exactly like the delete processMessage just did: a group admin may revoke somebody
	// else's message, and refusing here would let the reveal restore what was deleted.
	if sched != nil {
		if pm := msg.Message.GetProtocolMessage(); pm != nil && pm.GetType() == waProto.ProtocolMessage_REVOKE && pm.GetKey().GetID() != "" {
			sched.cancelled(pm.GetKey().GetID(), msg.Info.Chat.String(), msg.Info.Sender.String(), msg.Info.IsFromMe, false)
		}
	}
}

// processMessage stores one decoded message. stored is true when a row was written to
// messages (false for revokes, edits and content the bridge does not store). err is set only
// when the database refused the write, so that the caller can try again later.
func processMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) (stored bool, err error) {
	// Save message to database
	chatJID := msg.Info.Chat.String()
	sender := msg.Info.Sender.User

	// Extract LID<->PN mappings from event metadata, first: the edit check below may need
	// the pair this very event brings.
	storeLIDMappingsFromEvent(client, messageStore, msg.Info.MessageSource, logger)

	// One photo or video of an album arrives wrapped in associatedChildMessage (until
	// 15 Dec 2026 skipped as "no text/media"). A revealed scheduled message can be wrapped
	// the same way.
	if inner := msg.Message.GetAssociatedChildMessage().GetMessage(); inner != nil {
		msg.Message = inner
	}

	// If this is a REVOKE (a message was deleted for everyone), drop the local copy and stop.
	// Covers revokes received from others and revokes done from another linked device.
	if pm := msg.Message.GetProtocolMessage(); pm != nil && pm.GetType() == waProto.ProtocolMessage_REVOKE {
		targetID := pm.GetKey().GetID()
		if targetID != "" {
			if err := messageStore.DeleteMessageByID(targetID, chatJID); err != nil {
				logger.Warnf("Failed to delete revoked message %s locally: %v", targetID, err)
			} else {
				logger.Infof("Revoked message %s removed from local DB", targetID)
			}
		}
		return false, nil
	}

	// An EDIT: replace the text of the stored message. Until 15 Dec 2026 edits were skipped
	// as "no text/media" and the database kept the text from before the edit.
	if pm := msg.Message.GetProtocolMessage(); pm != nil && pm.GetType() == waProto.ProtocolMessage_MESSAGE_EDIT {
		targetID := pm.GetKey().GetID()
		edited := pm.GetEditedMessage()
		if inner := edited.GetDocumentWithCaptionMessage().GetMessage(); inner != nil {
			edited = inner // documents with a caption are edited inside this wrapper
		}
		newContent := extractTextContent(edited)
		// An empty text is a real edit only for media: the caption was removed.
		isMedia := edited.GetImageMessage() != nil || edited.GetVideoMessage() != nil || edited.GetDocumentMessage() != nil
		if targetID == "" || (newContent == "" && !isMedia) {
			logger.Infof("Skipped edit %s in %s: no target or no text, fields=%v", msg.Info.ID, chatJID, populatedFields(edited))
			return false, nil
		}
		editTS := pm.GetTimestampMS()
		if editTS == 0 {
			editTS = msg.Info.Timestamp.UnixMilli()
		}
		n, err := messageStore.UpdateMessageContent(targetID, chatJID, msg.Info.Sender.ToNonAD().String(), msg.Info.IsFromMe, newContent, editTS)
		switch {
		case err != nil:
			logger.Warnf("Failed to apply edit to message %s in %s: %v", targetID, chatJID, err)
			return false, err // an edit kept for a scheduled message is tried again (applyHeldEdits)
		case n == 0:
			logger.Infof("Edit for message %s in %s not applied: message not in the database, sent by someone else, or older than the edit already applied", targetID, chatJID)
		default:
			logger.Infof("Edited message %s in %s: content updated", targetID, chatJID)
		}
		return false, nil
	}

	// Get appropriate chat name (pass nil for conversation since we don't have one for regular messages)
	name := GetChatName(client, messageStore, msg.Info.Chat, chatJID, nil, sender, logger)

	// Update chat in database with the message timestamp (keeps last message time updated)
	err = messageStore.StoreChat(chatJID, name, msg.Info.Timestamp)
	if err != nil {
		logger.Warnf("Failed to store chat: %v", err)
	}

	// Extract text content
	content := extractTextContent(msg.Message)

	// Extract media info
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message, msg.Info.ID)

	// Skip if there's no content and no media. Log only the field names (never content):
	// voice notes stopped arriving on 2026-09-11 and were dropped here without a trace.
	if content == "" && mediaType == "" {
		logger.Infof("Skipped message %s in %s (from_me=%v): no text/media, fields=%v", msg.Info.ID, chatJID, msg.Info.IsFromMe, populatedFields(msg.Message))
		return false, nil
	}

	// Store message in database
	err = messageStore.StoreMessage(
		msg.Info.ID,
		chatJID,
		sender,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
	)

	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
		return false, err
	} else {
		// Log message reception
		timestamp := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
		direction := "←"
		if msg.Info.IsFromMe {
			direction = "→"
		}

		// Log based on message type
		if mediaType != "" {
			fmt.Printf("[%s] %s %s: [%s: %s] %s\n", timestamp, direction, sender, mediaType, filename, content)
		} else if content != "" {
			fmt.Printf("[%s] %s %s: %s\n", timestamp, direction, sender, content)
		}
	}
	return true, nil
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
}

// ----- Group management request/response types -----
type CreateGroupRequest struct {
	Name         string   `json:"name"`
	Participants []string `json:"participants"`
}

type CreateGroupResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	JID     string `json:"jid,omitempty"`
}

type JoinGroupRequest struct {
	Invite string `json:"invite"`
}

type JoinGroupResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	JID     string `json:"jid,omitempty"`
}

type LeaveGroupRequest struct {
	JID string `json:"jid"`
}

type UpdateGroupParticipantsRequest struct {
	JID          string   `json:"jid"`
	Action       string   `json:"action"`
	Participants []string `json:"participants"`
}

type SetGroupNameRequest struct {
	JID  string `json:"jid"`
	Name string `json:"name"`
}

type SetGroupPhotoRequest struct {
	JID       string `json:"jid"`
	ImagePath string `json:"image_path"`
}

type BasicResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

type GetContactGroupsRequest struct {
	JID string `json:"jid"`
}

type GroupResult struct {
	JID              string `json:"jid"`
	Name             string `json:"name"`
	ParticipantCount int    `json:"participant_count"`
}

type GetContactGroupsResponse struct {
	Success bool          `json:"success"`
	Message string        `json:"message"`
	Groups  []GroupResult `json:"groups,omitempty"`
}

// --- New request/response types for extended tools ---

type GetGroupInfoRequest struct {
	JID string `json:"jid"`
}

type ParticipantInfo struct {
	JID     string `json:"jid"`
	Phone   string `json:"phone"`
	Name    string `json:"name"`
	IsAdmin bool   `json:"is_admin"`
}

type GroupInfoData struct {
	JID          string            `json:"jid"`
	Name         string            `json:"name"`
	Topic        string            `json:"topic"`
	Announce     bool              `json:"announce"`
	Locked       bool              `json:"locked"`
	Participants []ParticipantInfo `json:"participants"`
}

type GetGroupInfoResponse struct {
	Success bool           `json:"success"`
	Message string         `json:"message"`
	Group   *GroupInfoData `json:"group,omitempty"`
}

type GetGroupInviteLinkRequest struct {
	JID   string `json:"jid"`
	Reset bool   `json:"reset"`
}

type GetGroupInviteLinkResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Link    string `json:"link,omitempty"`
}

type SetGroupTopicRequest struct {
	JID   string `json:"jid"`
	Topic string `json:"topic"`
}

type SetGroupAnnounceRequest struct {
	JID      string `json:"jid"`
	Announce bool   `json:"announce"`
}

type SetGroupLockedRequest struct {
	JID    string `json:"jid"`
	Locked bool   `json:"locked"`
}

type SetGroupJoinApprovalRequest struct {
	JID  string `json:"jid"`
	Mode bool   `json:"mode"`
}

type IsOnWhatsAppRequest struct {
	Phones []string `json:"phones"`
}

type IsOnWhatsAppResult struct {
	Phone        string `json:"phone"`
	IsOnWhatsApp bool   `json:"is_on_whatsapp"`
	JID          string `json:"jid,omitempty"`
}

type IsOnWhatsAppResponse struct {
	Success bool                 `json:"success"`
	Message string               `json:"message"`
	Results []IsOnWhatsAppResult `json:"results,omitempty"`
}

type SendReactionRequest struct {
	ChatJID   string `json:"chat_jid"`
	SenderJID string `json:"sender_jid"`
	MessageID string `json:"message_id"`
	Reaction  string `json:"reaction"`
}

type EditMessageRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
	NewText   string `json:"new_text"`
}

type DeleteMessageRequest struct {
	ChatJID   string `json:"chat_jid"`
	SenderJID string `json:"sender_jid"`
	MessageID string `json:"message_id"`
}

type MarkReadRequest struct {
	ChatJID    string   `json:"chat_jid"`
	SenderJID  string   `json:"sender_jid"`
	MessageIDs []string `json:"message_ids"`
}

type CreatePollRequest struct {
	ChatJID       string   `json:"chat_jid"`
	Question      string   `json:"question"`
	Options       []string `json:"options"`
	MaxSelections int      `json:"max_selections"`
}

type SendReplyRequest struct {
	ChatJID         string `json:"chat_jid"`
	QuotedMessageID string `json:"quoted_message_id"`
	QuotedSenderJID string `json:"quoted_sender_jid"`
	Message         string `json:"message"`
	QuotedContent   string `json:"quoted_content"`
}

type SendPresenceRequest struct {
	Presence string `json:"presence"`
}

type SetStatusMessageRequest struct {
	Message string `json:"message"`
}

type CreateNewsletterRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type CreateNewsletterResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	JID     string `json:"jid,omitempty"`
	Name    string `json:"name,omitempty"`
}

type NewsletterInfo struct {
	JID         string `json:"jid"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type GetNewslettersResponse struct {
	Success     bool             `json:"success"`
	Message     string           `json:"message"`
	Newsletters []NewsletterInfo `json:"newsletters,omitempty"`
}

type NewsletterSendRequest struct {
	JID     string `json:"jid"`
	Message string `json:"message"`
}

type SendStatusRequest struct {
	Message string `json:"message"`
}

type LinkGroupRequest struct {
	ParentJID string `json:"parent_jid"`
	ChildJID  string `json:"child_jid"`
}

type UnlinkGroupRequest struct {
	ParentJID string `json:"parent_jid"`
	ChildJID  string `json:"child_jid"`
}

type GetSubGroupsRequest struct {
	JID string `json:"jid"`
}

type SubGroupInfo struct {
	JID  string `json:"jid"`
	Name string `json:"name"`
}

type GetSubGroupsResponse struct {
	Success bool           `json:"success"`
	Message string         `json:"message"`
	Groups  []SubGroupInfo `json:"groups,omitempty"`
}

// Store additional media info in the database
func (store *MessageStore) StoreMediaInfo(id, chatJID, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	_, err := store.db.Exec(
		"UPDATE messages SET url = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	err := store.db.QueryRow(
		"SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

// Function to download media from a message
func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, error) {
	// Query the database for the message
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var err error

	// First, check if we already have this file
	chatDir := filepath.Join(globalAbsStoragePath, strings.ReplaceAll(chatJID, ":", "_"))
	localPath := ""

	// Get media info from the database
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err = messageStore.GetMediaInfo(messageID, chatJID)

	if err != nil {
		// Try to get basic info if extended info isn't available
		err = messageStore.db.QueryRow(
			"SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
			messageID, chatJID,
		).Scan(&mediaType, &filename)

		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to find message: %v", err)
		}
	}

	// Check if this is a media message
	if mediaType == "" {
		return false, "", "", "", fmt.Errorf("not a media message")
	}

	// Create directory for the chat if it doesn't exist
	if err := os.MkdirAll(chatDir, 0755); err != nil {
		return false, "", "", "", fmt.Errorf("failed to create chat directory: %v", err)
	}

	// Ensure filename includes messageID for uniqueness (fix for old DB entries)
	if messageID != "" && !strings.Contains(filename, messageID) {
		ext := filepath.Ext(filename)
		base := strings.TrimSuffix(filename, ext)
		filename = base + "_" + messageID + ext
	}

	// Generate a local path for the file
	localPath = filepath.Join(chatDir, filename)

	// Get absolute path
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to get absolute path: %v", err)
	}

	// Check if file already exists
	if _, err := os.Stat(localPath); err == nil {
		// File exists, return it
		return true, mediaType, filename, absPath, nil
	}

	// If we don't have all the media info we need, we can't download
	if url == "" || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return false, "", "", "", fmt.Errorf("incomplete media information for download")
	}

	fmt.Printf("Attempting to download media for message %s in chat %s...\n", messageID, chatJID)

	// Extract direct path from URL
	directPath := extractDirectPathFromURL(url)

	// Create a downloader that implements DownloadableMessage
	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	case "sticker":
		waMediaType = whatsmeow.MediaImage // Stickers are handled as images
	default:
		return false, "", "", "", fmt.Errorf("unsupported media type: %s", mediaType)
	}

	downloader := &MediaDownloader{
		URL:           url,
		DirectPath:    directPath,
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType,
	}

	// Download the media using whatsmeow client - Update to use context
	mediaData, err := client.Download(context.Background(), downloader)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to download media: %v", err)
	}

	// Save the downloaded media to file
	if err := os.WriteFile(localPath, mediaData, 0644); err != nil {
		return false, "", "", "", fmt.Errorf("failed to save media file: %v", err)
	}

	fmt.Printf("Successfully downloaded %s media to %s (%d bytes)\n", mediaType, absPath, len(mediaData))
	return true, mediaType, filename, absPath, nil
}

// Extract direct path from a WhatsApp media URL
func extractDirectPathFromURL(url string) string {
	// The direct path is typically in the URL, we need to extract it
	// Example URL: https://mmg.whatsapp.net/v/t62.7118-24/13812002_698058036224062_3424455886509161511_n.enc?ccb=11-4&oh=...

	// Find the path part after the domain
	parts := strings.SplitN(url, ".net/", 2)
	if len(parts) < 2 {
		return url // Return original URL if parsing fails
	}

	// Keep the query string: it carries the oh/oe signature. whatsmeow (since 2026-09)
	// downloads only by DirectPath and appends "&hash=...", so a path without the query
	// is unsigned and the CDN answers 403 for every media type.
	return "/" + parts[1]
}

// Start a REST API server to expose the WhatsApp client functionality
// requireToken wraps the API mux: when a token is configured, requests without the
// matching bearer token get 401. Constant-time compare so the token can't be probed.
func requireToken(next http.Handler) http.Handler {
	if apiToken == "" {
		return next
	}
	expected := []byte("Bearer " + apiToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, expected) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "unauthorized: missing or wrong bearer token",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func loadTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if len(token) < 16 {
		return "", fmt.Errorf("token in %s is shorter than 16 characters", path)
	}
	return token, nil
}

func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, port int) {
	// Handler for pairing by phone number: POST {"phone": "40722123456"} -> {"code": "ABCD-EFGH"}.
	// The code is typed on the phone: WhatsApp > Linked devices > Link a device >
	// "Link with phone number instead". A second request for the SAME number while the code is
	// young and its socket alive returns the same code (reused: true) instead of killing it.
	http.HandleFunc("/api/pair", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "use POST"})
			return
		}
		if client.Store.ID != nil {
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "already linked; nothing to pair"})
			return
		}
		pc := pairing
		if pc == nil || !pc.active.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": errPairingNotRunning.Error()})
			return
		}
		var req struct {
			Phone string `json:"phone"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Phone) == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "body must be {\"phone\": \"<international number, digits only>\"}"})
			return
		}
		res, err := pc.Request(req.Phone)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, errPairingNotRunning) {
				status = http.StatusServiceUnavailable
			}
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": err.Error()})
			return
		}
		msg := "New code. Type it on the phone right away. Do not ask for another code while this one is valid."
		if res.reused {
			msg = "Same code as before: the bridge still has it open. Type this one; asking again returns it again."
		}
		expires := pairCodeNominalSec - res.ageSec
		if expires < 0 {
			expires = 0
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":        true,
			"code":           res.code,
			"reused":         res.reused,
			"age_sec":        res.ageSec,
			"expires_in_sec": expires,
			"message":        msg,
			"instructions":   "On the phone: WhatsApp > Settings > Linked devices > Link a device > Link with phone number instead, then type the code.",
		})
	})

	// Handler for pairing by QR: POST (no body) -> the current QR ref as a string, a PNG in the
	// storage path and a half-block text rendering. The QR is never written to the log.
	http.HandleFunc("/api/qr", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "use POST"})
			return
		}
		if client.Store.ID != nil {
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "already linked; nothing to pair"})
			return
		}
		pc := pairing
		if pc == nil || !pc.active.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": errPairingNotRunning.Error()})
			return
		}
		res, err := pc.RequestQR()
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, errPairingNotRunning) {
				status = http.StatusServiceUnavailable
			}
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": err.Error()})
			return
		}
		msg := fmt.Sprintf("QR %d of %d, valid about %ds; %d more will follow on the same login socket. "+
			"Show the image; the person scans it with WhatsApp > Settings > Linked devices > Link a device. "+
			"Call qr again only when this one has expired: it returns the current QR, it does not reset anything.",
			res.refIndex, res.refTotal, res.expiresIn, res.refsLeft)
		if res.switched {
			msg = "Switched from the pairing code to QR: the earlier code no longer works. " + msg
		}
		if res.imageErr != "" {
			msg += " The PNG could not be written (" + res.imageErr + "); use text_qr."
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":        true,
			"qr":             res.qr,
			"image_path":     res.imagePath,
			"text_qr":        res.textQR,
			"expires_in_sec": res.expiresIn,
			"refs_left":      res.refsLeft,
			"message":        msg,
		})
	})

	// Handler for sending messages
	http.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" {
			http.Error(w, "Message or media path is required", http.StatusBadRequest)
			return
		}

		fmt.Println("Received request to send message", req.Message, req.MediaPath)

		// Send the message
		success, message := sendWhatsAppMessage(client, messageStore, req.Recipient, req.Message, req.MediaPath)
		fmt.Println("Message sent", success, message)
		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Set appropriate status code
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}

		// Send response
		json.NewEncoder(w).Encode(SendMessageResponse{
			Success: success,
			Message: message,
		})
	})

	// Handler for downloading media
	http.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		// Download the media
		success, mediaType, filename, path, err := downloadMedia(client, messageStore, req.MessageID, req.ChatJID)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle download result
		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}

			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		// Send successful response
		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:  true,
			Message:  fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename: filename,
			Path:     path,
		})
	})

	// Handler for creating groups
	http.HandleFunc("/api/create_group", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req CreateGroupRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.Name == "" {
			http.Error(w, "Name is required", http.StatusBadRequest)
			return
		}
		success, msg, jid := createGroup(client, req.Name, req.Participants)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(CreateGroupResponse{Success: success, Message: msg, JID: jid})
	})

	// Handler for joining groups with invite links
	http.HandleFunc("/api/join_group", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req JoinGroupRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.Invite == "" {
			http.Error(w, "Invite link is required", http.StatusBadRequest)
			return
		}
		success, msg, jid := joinGroupWithLink(client, req.Invite)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(JoinGroupResponse{Success: success, Message: msg, JID: jid})
	})

	// Handler for leaving groups
	http.HandleFunc("/api/leave_group", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req LeaveGroupRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" {
			http.Error(w, "Group JID is required", http.StatusBadRequest)
			return
		}
		success, msg := leaveGroup(client, req.JID)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	// Handler for updating group participants
	http.HandleFunc("/api/update_group_participants", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req UpdateGroupParticipantsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" || req.Action == "" {
			http.Error(w, "Group JID and action are required", http.StatusBadRequest)
			return
		}
		success, msg := updateGroupParticipants(client, req.JID, req.Action, req.Participants)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	// Handler for setting group name
	http.HandleFunc("/api/set_group_name", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SetGroupNameRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" || req.Name == "" {
			http.Error(w, "Group JID and name are required", http.StatusBadRequest)
			return
		}
		success, msg := setGroupName(client, req.JID, req.Name)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	// Handler for setting group photo
	http.HandleFunc("/api/set_group_photo", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SetGroupPhotoRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" || req.ImagePath == "" {
			http.Error(w, "Group JID and image_path are required", http.StatusBadRequest)
			return
		}
		success, msg := setGroupPhoto(client, req.JID, req.ImagePath)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/get_contact_groups", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req GetContactGroupsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" {
			http.Error(w, "JID is required", http.StatusBadRequest)
			return
		}
		success, msg, groups := getContactGroups(client, req.JID)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(GetContactGroupsResponse{Success: success, Message: msg, Groups: groups})
	})

	// --- New handlers for extended tools ---

	http.HandleFunc("/api/get_group_info", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req GetGroupInfoRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" {
			http.Error(w, "jid is required", http.StatusBadRequest)
			return
		}
		success, msg, data := getGroupInfo(client, req.JID)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(GetGroupInfoResponse{Success: success, Message: msg, Group: data})
	})

	http.HandleFunc("/api/get_group_invite_link", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req GetGroupInviteLinkRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" {
			http.Error(w, "jid is required", http.StatusBadRequest)
			return
		}
		success, msg, link := getGroupInviteLink(client, req.JID, req.Reset)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(GetGroupInviteLinkResponse{Success: success, Message: msg, Link: link})
	})

	http.HandleFunc("/api/set_group_topic", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SetGroupTopicRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" {
			http.Error(w, "jid is required", http.StatusBadRequest)
			return
		}
		success, msg := setGroupTopic(client, req.JID, req.Topic)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/set_group_announce", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SetGroupAnnounceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" {
			http.Error(w, "jid is required", http.StatusBadRequest)
			return
		}
		success, msg := setGroupAnnounce(client, req.JID, req.Announce)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/set_group_locked", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SetGroupLockedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" {
			http.Error(w, "jid is required", http.StatusBadRequest)
			return
		}
		success, msg := setGroupLocked(client, req.JID, req.Locked)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/set_group_join_approval", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SetGroupJoinApprovalRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" {
			http.Error(w, "jid is required", http.StatusBadRequest)
			return
		}
		success, msg := setGroupJoinApproval(client, req.JID, req.Mode)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/is_on_whatsapp", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req IsOnWhatsAppRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if len(req.Phones) == 0 {
			http.Error(w, "phones list is required", http.StatusBadRequest)
			return
		}
		success, msg, results := isOnWhatsApp(client, req.Phones)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(IsOnWhatsAppResponse{Success: success, Message: msg, Results: results})
	})

	http.HandleFunc("/api/send_reaction", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SendReactionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.ChatJID == "" || req.MessageID == "" {
			http.Error(w, "chat_jid and message_id are required", http.StatusBadRequest)
			return
		}
		success, msg := sendReaction(client, req.ChatJID, req.SenderJID, req.MessageID, req.Reaction)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/edit_message", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req EditMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.ChatJID == "" || req.MessageID == "" || req.NewText == "" {
			http.Error(w, "chat_jid, message_id, and new_text are required", http.StatusBadRequest)
			return
		}
		success, msg := editMessage(client, req.ChatJID, req.MessageID, req.NewText)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/delete_message", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req DeleteMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.ChatJID == "" || req.MessageID == "" {
			http.Error(w, "chat_jid and message_id are required", http.StatusBadRequest)
			return
		}
		success, msg := deleteMessage(client, messageStore, req.ChatJID, req.SenderJID, req.MessageID)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/mark_read", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req MarkReadRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.ChatJID == "" || len(req.MessageIDs) == 0 {
			http.Error(w, "chat_jid and message_ids are required", http.StatusBadRequest)
			return
		}
		success, msg := markRead(client, req.ChatJID, req.SenderJID, req.MessageIDs)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/create_poll", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req CreatePollRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.ChatJID == "" || req.Question == "" || len(req.Options) < 2 {
			http.Error(w, "chat_jid, question, and at least 2 options are required", http.StatusBadRequest)
			return
		}
		if req.MaxSelections <= 0 {
			req.MaxSelections = 1
		}
		success, msg := createPoll(client, req.ChatJID, req.Question, req.Options, req.MaxSelections)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/send_reply", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SendReplyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.ChatJID == "" || req.QuotedMessageID == "" || req.Message == "" {
			http.Error(w, "chat_jid, quoted_message_id, and message are required", http.StatusBadRequest)
			return
		}
		success, msg := sendReply(client, req.ChatJID, req.QuotedMessageID, req.QuotedSenderJID, req.Message, req.QuotedContent)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/send_presence", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SendPresenceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.Presence == "" {
			http.Error(w, "presence is required", http.StatusBadRequest)
			return
		}
		success, msg := sendPresence(client, req.Presence)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/set_status_message", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SetStatusMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.Message == "" {
			http.Error(w, "message is required", http.StatusBadRequest)
			return
		}
		success, msg := setStatusMessage(client, req.Message)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/create_newsletter", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req CreateNewsletterRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.Name == "" {
			http.Error(w, "name is required", http.StatusBadRequest)
			return
		}
		success, msg, jid, name := createNewsletter(client, req.Name, req.Description)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(CreateNewsletterResponse{Success: success, Message: msg, JID: jid, Name: name})
	})

	http.HandleFunc("/api/get_newsletters", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		success, msg, newsletters := getNewsletters(client)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(GetNewslettersResponse{Success: success, Message: msg, Newsletters: newsletters})
	})

	http.HandleFunc("/api/newsletter_send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req NewsletterSendRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" || req.Message == "" {
			http.Error(w, "jid and message are required", http.StatusBadRequest)
			return
		}
		success, msg := newsletterSend(client, req.JID, req.Message)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/send_status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SendStatusRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.Message == "" {
			http.Error(w, "message is required", http.StatusBadRequest)
			return
		}
		success, msg := sendStatus(client, req.Message)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/link_group", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req LinkGroupRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.ParentJID == "" || req.ChildJID == "" {
			http.Error(w, "parent_jid and child_jid are required", http.StatusBadRequest)
			return
		}
		success, msg := linkGroup(client, req.ParentJID, req.ChildJID)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/unlink_group", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req UnlinkGroupRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.ParentJID == "" || req.ChildJID == "" {
			http.Error(w, "parent_jid and child_jid are required", http.StatusBadRequest)
			return
		}
		success, msg := unlinkGroup(client, req.ParentJID, req.ChildJID)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(BasicResponse{Success: success, Message: msg})
	})

	http.HandleFunc("/api/get_sub_groups", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req GetSubGroupsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.JID == "" {
			http.Error(w, "jid is required", http.StatusBadRequest)
			return
		}
		success, msg, groups := getSubGroups(client, req.JID)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(GetSubGroupsResponse{Success: success, Message: msg, Groups: groups})
	})

	// Handler for connection status
	http.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		isConnected := client.IsConnected()
		isLoggedIn := client.Store.ID != nil
		ownJID := ""
		if client.Store.ID != nil {
			ownJID = client.Store.ID.ToNonAD().String() // clean form without :device suffix (e.g. 40720900690@s.whatsapp.net)
		}
		resp := map[string]interface{}{
			"connected": isConnected,
			"logged_in": isLoggedIn,
			"own_jid":   ownJID,
		}
		if !isLoggedIn && pairing != nil {
			resp["pairing"] = pairing.Status()
		}
		json.NewEncoder(w).Encode(resp)
	})

	// Handler for reconnecting
	http.HandleFunc("/api/reconnect", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Unlinked: the pairing loop owns the login socket; reconnect must not open another one.
		if client.Store.ID == nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "not logged in: this bridge is not linked yet, so there is nothing to reconnect. Link it with POST /api/pair {\"phone\": ...} (one pairing code).",
			})
			return
		}
		if client.IsConnected() {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": "already connected",
			})
			return
		}
		client.Disconnect()
		err := client.Connect()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("reconnect failed: %v", err),
			})
			return
		}
		time.Sleep(2 * time.Second)
		if !client.IsConnected() {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "reconnect attempted but still not connected",
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": "reconnected successfully",
		})
	})

	// Bind to loopback only. The REST API has NO authentication: any caller that can
	// reach this port can send messages as the linked account and download media. With
	// ":%d" the listener answered on every interface, so on an always-on machine in a
	// VPN/LAN the whole WhatsApp account was one unauthenticated HTTP call away.
	// Override with -bind only if you add authentication in front of it.
	serverAddr := fmt.Sprintf("%s:%d", bindHost, port)
	listener, err := net.Listen("tcp", serverAddr)
	if err != nil {
		fmt.Printf("ERROR: Cannot start REST API on port %d (is another instance running?): %v\n", port, err)
		os.Exit(1)
	}
	fmt.Printf("Starting REST API server on %s...\n", serverAddr)

	go func() {
		if err := http.Serve(listener, requireToken(http.DefaultServeMux)); err != nil {
			fmt.Printf("REST API server error: %v\n", err)
		}
	}()
}

func main() {
	// Set up logger
	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client...")

	// Define command-line flag for storage path
	storagePath := flag.String("storage-path", "store", "Absolute path to the directory where attachments and database should be stored.")
	bindFlag := flag.String("bind", bindHost, "Interface for the REST API. Keep it on loopback.")
	portFlag := flag.Int("port", 8080, "Port for the REST API. Use a different port per account when several bridges share a machine.")
	tokenFileFlag := flag.String("token-file", "", "File holding the REST API bearer token. Empty = no authentication. Required when other users share the machine.")
	qrFlag := flag.Bool("qr", false, "While not linked, keep a login socket open and print QR codes on stdout (also on when stdout is a terminal). Off by default: under launchd stdout is the log.")
	flag.Parse()
	bindHost = *bindFlag
	if *tokenFileFlag != "" {
		t, err := loadTokenFile(*tokenFileFlag)
		if err != nil {
			logger.Errorf("Cannot load API token: %v", err)
			os.Exit(1)
		}
		apiToken = t
		logger.Infof("REST API requires a bearer token (from %s)", *tokenFileFlag)
	} else {
		logger.Warnf("REST API has NO authentication: any local user can use this WhatsApp account. Set -token-file on shared machines.")
	}

	// Normalize the storage path
	if filepath.IsAbs(*storagePath) {
		globalAbsStoragePath = *storagePath
	} else {
		cwd, err := os.Getwd()
		if err != nil {
			logger.Errorf("Failed to get current working directory: %v", err)
			return
		}
		globalAbsStoragePath = filepath.Join(cwd, *storagePath)
	}
	logger.Infof("Using storage path: %s", globalAbsStoragePath)

	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", true)

	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(globalAbsStoragePath, 0755); err != nil {
		logger.Errorf("Failed to create store directory: %v", err)
		return
	}

	// Create a context
	ctx := context.Background()

	sessionDbPath := filepath.Join(globalAbsStoragePath, "whatsapp.db")
	container, err := sqlstore.New(ctx, "sqlite3", "file:"+sessionDbPath+"?_foreign_keys=on", dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(ctx)
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	// Create client instance. While unlinked, the wrapper lifts whatsmeow's pairing Debug lines to
	// INFO (summarised, no phone numbers); pairDebug is switched on/off by the pairing loop.
	pairDebug := &atomic.Bool{}
	clientLog := newPairingLogger(logger, pairDebug)
	clientLog.onEvent = func(evt string) {
		if pc := pairing; pc != nil {
			pc.loggerEvent(evt)
		}
	}
	// Initialize message store
	messageStore, err := NewMessageStore(globalAbsStoragePath)
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()

	// Scheduled messages: reveal keys and posts arrive as events (fork of whatsmeow, see
	// scheduled.go). The logger tap only writes diagnostic lines.
	sched := newScheduledHandler(messageStore, logger)
	client := whatsmeow.NewClient(deviceStore, sched.tap(clientLog))
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}
	sched.process = func(evt *events.Message) (bool, error) {
		return processMessage(client, messageStore, evt, logger)
	}
	// Ask the phone for messages this device could not get or decrypt. Until whatsmeow
	// 494ae5d (23 Nov 2026) "unavailable" messages were requested no matter what; now both
	// that and the delayed request after a failed decrypt need this switch. The answer comes
	// back as a normal events.Message and is stored by handleMessage.
	client.AutomaticMessageRerequestFromPhone = true

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, sched, v, logger)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySync(client, messageStore, sched, v, logger)

		case *events.ScheduledMessageReveal:
			sched.revealEvent(v)

		case *events.ScheduledMessagePost:
			sched.postEvent(v)

		case *events.UndecryptableMessage:
			// Keep the key of our own scheduled message even when its payload did not
			// decrypt: the payload can still come back from the phone.
			sched.ownKeyArrived(&v.Info)
			// Otherwise invisible: the message never reaches handleMessage.
			logger.Warnf("Undecryptable message %s in %s (from_me=%v, unavailable=%v, type=%q, fail_mode=%q)",
				v.Info.ID, v.Info.Chat.String(), v.Info.IsFromMe, v.IsUnavailable, v.UnavailableType, v.DecryptFailMode)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")
			sched.checkTap()
			go sched.retryPending()

		case *events.LoggedOut:
			// whatsmeow has already deleted the session. Exit so launchd (KeepAlive) restarts
			// the bridge unpaired: the pairing loop then runs and /api/pair works again,
			// without anyone needing sudo to restart the daemon.
			logger.Warnf("Device logged out (%v); exiting so the bridge restarts ready to pair again", v.Reason)
			go func() {
				time.Sleep(2 * time.Second)
				os.Exit(1)
			}()
		}
	})

	// Connect to WhatsApp
	restStarted := false
	if client.Store.ID == nil {
		// Not linked yet. Start the REST API first, so the device can be linked by a pairing
		// code from /api/pair (or, with -qr / a terminal, by scanning the QR on stdout).
		qrMode := *qrFlag || stdoutIsTerminal()
		qrFile := filepath.Join(globalAbsStoragePath, "pairing-qr.txt")
		_ = os.Remove(qrFile) // stale file from an older binary
		var qrOut func(string)
		if qrMode {
			qrOut = func(code string) {
				fmt.Println("\nScan this QR code with your WhatsApp app (or request a pairing code via POST /api/pair):")
				qrterminal.GenerateHalfBlock(code, qrterminal.L, os.Stdout)
				var buf bytes.Buffer
				qrterminal.GenerateHalfBlock(code, qrterminal.L, &buf)
				_ = os.WriteFile(qrFile, buf.Bytes(), 0600)
			}
		}
		pairing = newPairingController(waPairClient{client}, logger, qrMode, qrOut, pairDebug)
		pairing.qrDir = globalAbsStoragePath // PNGs from POST /api/qr
		startRESTServer(client, messageStore, *portFlag)
		restStarted = true
		pairCtx, stopPairSignals := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
		linked := pairing.Run(pairCtx)
		stopPairSignals()
		if qrMode {
			_ = os.Remove(qrFile)
		}
		if !linked {
			return
		}
		// After PairSuccess the server ends the login socket with stream error 515 and whatsmeow
		// reconnects by itself with the new session (connectionevents.go, case 515). That can take
		// longer than the old fixed 2s, so wait for the login to finish instead of exiting early.
		pairedAt := time.Now()
		for !client.IsLoggedIn() && time.Since(pairedAt) < 30*time.Second {
			time.Sleep(250 * time.Millisecond)
		}
		if !client.IsLoggedIn() {
			logger.Errorf("Linked, but not logged in 30s after pairing; exiting so the bridge restarts with the saved session")
			return
		}
		logger.Infof("pairing: session connected %ds after PairSuccess", int(time.Since(pairedAt).Seconds()))
		fmt.Println("\nSuccessfully connected and authenticated!")
	} else {
		// Already logged in, just connect
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}
		// Wait a moment for connection to stabilize
		time.Sleep(2 * time.Second)
	}

	if !client.IsConnected() {
		logger.Errorf("Failed to establish stable connection")
		return
	}

	fmt.Println("\n✓ Connected to WhatsApp! Type 'help' for commands.")

	// History sync happens automatically via whatsmeow on connect

	// Backfill LID->PN mappings in background (don't block REST server)
	go backfillLIDMappings(client, messageStore, logger)

	// Start REST API server (already running if we just went through pairing)
	if !restStarted {
		startRESTServer(client, messageStore, *portFlag)
	}

	// Create a channel to keep the main goroutine alive
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)

	fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")

	// Wait for termination signal
	<-exitChan

	fmt.Println("Disconnecting...")
	// Disconnect client
	client.Disconnect()
}

func backfillLIDMappings(client *whatsmeow.Client, store *MessageStore, logger waLog.Logger) {
	// Wait for history sync to populate Store.LIDs
	time.Sleep(10 * time.Second)
	fmt.Println("Backfill: starting LID->PN mapping scan...")

	rows, err := store.db.Query("SELECT DISTINCT jid FROM chats WHERE jid LIKE '%@lid'")
	if err != nil {
		logger.Warnf("Backfill: failed to query LID chats: %v", err)
		return
	}
	defer rows.Close()

	var lids []string
	for rows.Next() {
		var lidStr string
		if err := rows.Scan(&lidStr); err == nil {
			lids = append(lids, lidStr)
		}
	}
	fmt.Printf("Backfill: found %d LID chats to resolve\n", len(lids))

	count := 0
	for _, lidStr := range lids {
		lid, err := types.ParseJID(lidStr)
		if err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		pn, err := client.Store.LIDs.GetPNForLID(ctx, lid)
		cancel()
		if err == nil && !pn.IsEmpty() && pn.Server == types.DefaultUserServer {
			if store.StoreLIDMapping(lid.String(), pn.String(), "backfill") == nil {
				count++
				fmt.Printf("Backfill: %s -> %s\n", lid, pn)
			}
		}
	}
	fmt.Printf("Backfill: seeded %d/%d LID->PN mappings from whatsmeow store\n", count, len(lids))
}

// populatedFields lists the top-level fields set on a message (names only, no values),
// for diagnosing message types the bridge does not handle yet.
func populatedFields(m *waProto.Message) []string {
	if m == nil {
		return nil
	}
	var names []string
	m.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		names = append(names, string(fd.Name()))
		return true
	})
	return names
}

func lastDigits(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// isRealName reports whether s looks like a human-readable name rather than a
// bare identifier (a LID or a phone number). It requires at least one letter,
// which rejects all-numeric "names" such as "169440771625138" or "40720900690".
func isRealName(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" {
		// Chat exists with a name, use that
		logger.Infof("Using existing chat name for %s: %s", chatJID, existingName)
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat
		logger.Infof("Getting name for group: %s", chatJID)

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info
		if name == "" {
			groupInfo, err := client.GetGroupInfo(context.Background(), jid)
			if err == nil && groupInfo.Name != "" {
				name = groupInfo.Name
			} else {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %s", name)
	} else {
		// This is an individual contact
		logger.Infof("Getting name for contact: %s", chatJID)

		// Prefer the contact's real full name from whatsmeow's contact store.
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
		if err == nil && isRealName(contact.FullName) {
			name = contact.FullName
		} else if jid.Server == types.HiddenUserServer {
			// New @lid contact with no stored name. Resolve LID -> PN via the
			// jid_mappings table and reuse the real name already on the PN chat
			// row. We must NEVER fall back to the message `sender` here: for an
			// OUTGOING message `sender` is the OWNER's own LID, so doing so would
			// overwrite the other party's chat name with our own number -- this
			// is the @lid chat-name corruption bug this branch fixes.
			var pnJID string
			if e := messageStore.db.QueryRow(
				"SELECT pn_jid FROM jid_mappings WHERE lid_jid = ?", chatJID,
			).Scan(&pnJID); e == nil && pnJID != "" {
				var pnName string
				if e := messageStore.db.QueryRow(
					"SELECT name FROM chats WHERE jid = ?", pnJID,
				).Scan(&pnName); e == nil && isRealName(pnName) {
					name = pnName
				} else if pn, e := types.ParseJID(pnJID); e == nil && pn.User != "" {
					// No real name yet, but the phone number beats a bare LID.
					name = pn.User
				}
			}
		}

		// Absolute last resort: the chat's own JID user part (the phone number
		// for a PN chat, the LID for an unresolved @lid chat). Never the sender.
		if name == "" {
			name = jid.User
		}

		logger.Infof("Using contact name: %s", name)
	}

	return name
}

// Handle history sync events
func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, sched *scheduledHandler, historySync *events.HistorySync, logger waLog.Logger) {
	fmt.Printf("Received history sync event with %d conversations\n", len(historySync.Data.Conversations))

	syncedCount := 0
	for _, conversation := range historySync.Data.Conversations {
		// Parse JID from the conversation
		if conversation.ID == nil {
			continue
		}

		chatJID := *conversation.ID

		// Try to parse the JID
		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %v", chatJID, err)
			continue
		}

		// Get appropriate chat name by passing the history sync conversation directly
		name := GetChatName(client, messageStore, jid, chatJID, conversation, "", logger)

		// Process messages
		messages := conversation.Messages
		if len(messages) > 0 {
			// Update chat with latest message timestamp
			latestMsg := messages[0]
			if latestMsg == nil || latestMsg.Message == nil {
				continue
			}

			// Get timestamp from message info
			timestamp := time.Time{}
			if ts := latestMsg.Message.GetMessageTimestamp(); ts != 0 {
				timestamp = time.Unix(int64(ts), 0)
			} else {
				continue
			}

			messageStore.StoreChat(chatJID, name, timestamp)

			// Store messages
			for _, msg := range messages {
				if msg == nil || msg.Message == nil {
					continue
				}

				// A scheduled message still sealed: keep it (and its key, when the phone
				// sent one) instead of dropping it below as "no content".
				if sched != nil && msg.Message.Message.GetConditionalRevealMessage() != nil {
					fromMe := msg.Message.GetKey().GetFromMe()
					senderJID := chatJID
					if fromMe && client.Store.ID != nil {
						senderJID = client.Store.ID.ToNonAD().String()
					} else if p := msg.Message.GetKey().GetParticipant(); p != "" {
						senderJID = p
					} else if p := msg.Message.GetParticipant(); p != "" {
						senderJID = p
					}
					ts := time.Now()
					if t := msg.Message.GetMessageTimestamp(); t != 0 {
						ts = time.Unix(int64(t), 0)
					}
					meta := msg.Message.GetScheduledMessageMetadata()
					sched.historyMessageArrived(chatJID, msg.Message.GetKey().GetID(), senderJID, fromMe, ts,
						msg.Message.Message.GetConditionalRevealMessage(),
						meta.GetRevealKeyID(), meta.GetRevealKey(), int64(meta.GetScheduledTime()))
					continue
				}

				// One of our own scheduled messages, not posted yet: the phone sends it in
				// clear, with the reveal key next to it (WAWebParseWebMessageInfoApi). Hold
				// it until the server posts it instead of storing it as sent.
				if sched != nil && msg.Message.GetKey().GetFromMe() && client.Store.ID != nil {
					if meta := msg.Message.GetScheduledMessageMetadata(); meta != nil && sched.historyOwnPending(
						chatJID, msg.Message.GetKey().GetID(), client.Store.ID.ToNonAD().String(),
						msg.Message.Message, meta.GetRevealKeyID(), meta.GetRevealKey(), int64(meta.GetScheduledTime())) {
						continue
					}
				}

				// Extract text content
				content := extractTextContent(msg.Message.Message)

				// Extract media info
				var mediaType, filename, url string
				var mediaKey, fileSHA256, fileEncSHA256 []byte
				var fileLength uint64

				// Extract message ID early for unique filename generation
				msgID := ""
				if msg.Message.Key != nil && msg.Message.Key.ID != nil {
					msgID = *msg.Message.Key.ID
				}

				if msg.Message.Message != nil {
					mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength = extractMediaInfo(msg.Message.Message, msgID)
				}

				// Log the message content for debugging
				logger.Infof("Message content: %v, Media Type: %v", content, mediaType)

				// Skip messages with no content and no media
				if content == "" && mediaType == "" {
					continue
				}

				// Determine sender
				var sender string
				isFromMe := false
				if msg.Message.Key != nil {
					if msg.Message.Key.FromMe != nil {
						isFromMe = *msg.Message.Key.FromMe
					}
					if !isFromMe && msg.Message.Key.Participant != nil && *msg.Message.Key.Participant != "" {
						sender = *msg.Message.Key.Participant
					} else if isFromMe {
						sender = client.Store.ID.User
					} else {
						sender = jid.User
					}
				} else {
					sender = jid.User
				}

				// Store message (msgID already extracted above)

				// Get message timestamp
				timestamp := time.Time{}
				if ts := msg.Message.GetMessageTimestamp(); ts != 0 {
					timestamp = time.Unix(int64(ts), 0)
				} else {
					continue
				}

				err = messageStore.StoreMessage(
					msgID,
					chatJID,
					sender,
					content,
					timestamp,
					isFromMe,
					mediaType,
					filename,
					url,
					mediaKey,
					fileSHA256,
					fileEncSHA256,
					fileLength,
				)
				if err != nil {
					logger.Warnf("Failed to store history message: %v", err)
				} else {
					syncedCount++
					if sched != nil {
						sched.materialized(msgID, chatJID)
					}
					// Log successful message storage
					if mediaType != "" {
						logger.Infof("Stored message: [%s] %s -> %s: [%s: %s] %s",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, mediaType, filename, content)
					} else {
						logger.Infof("Stored message: [%s] %s -> %s: %s",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, content)
					}
				}
			}
		}
	}

	fmt.Printf("History sync complete. Stored %d messages.\n", syncedCount)
}

// Request history sync from the server
func requestHistorySync(client *whatsmeow.Client) {
	if client == nil {
		fmt.Println("Client is not initialized. Cannot request history sync.")
		return
	}

	if !client.IsConnected() {
		fmt.Println("Client is not connected. Please ensure you are connected to WhatsApp first.")
		return
	}

	if client.Store.ID == nil {
		fmt.Println("Client is not logged in. Please scan the QR code first.")
		return
	}

	// On-demand history sync requires a specific message reference
	fmt.Println("History sync is handled automatically by whatsmeow on connect.")
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file
func analyzeOggOpus(data []byte) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Parse Ogg pages to find the last page with a valid granule position
	var lastGranule uint64
	var sampleRate uint32 = 48000 // Default Opus sample rate
	var preSkip uint16 = 0
	var foundOpusHead bool

	// Scan through the file looking for Ogg pages
	for i := 0; i < len(data); {
		// Check if we have enough data to read Ogg page header
		if i+27 >= len(data) {
			break
		}

		// Verify Ogg page signature
		if string(data[i:i+4]) != "OggS" {
			// Skip until next potential page
			i++
			continue
		}

		// Extract header fields
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		// Extract segment table
		if i+27+numSegments >= len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		// Calculate page size
		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}

		// Check if we're looking at an OpusHead packet (should be in first few pages)
		if !foundOpusHead && pageSeqNum <= 1 {
			// Look for "OpusHead" marker in this page
			pageData := data[i : i+pageSize]
			headPos := bytes.Index(pageData, []byte("OpusHead"))
			if headPos >= 0 && headPos+12 < len(pageData) {
				// Found OpusHead, extract sample rate and pre-skip
				// OpusHead format: Magic(8) + Version(1) + Channels(1) + PreSkip(2) + SampleRate(4) + ...
				headPos += 8 // Skip "OpusHead" marker
				// PreSkip is 2 bytes at offset 10
				if headPos+12 <= len(pageData) {
					preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
					sampleRate = binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
					foundOpusHead = true
					fmt.Printf("Found OpusHead: sampleRate=%d, preSkip=%d\n", sampleRate, preSkip)
				}
			}
		}

		// Keep track of last valid granule position
		if granulePos != 0 {
			lastGranule = granulePos
		}

		// Move to next page
		i += pageSize
	}

	if !foundOpusHead {
		fmt.Println("Warning: OpusHead not found, using default values")
	}

	// Calculate duration based on granule position
	if lastGranule > 0 {
		// Formula for duration: (lastGranule - preSkip) / sampleRate
		durationSeconds := float64(lastGranule-uint64(preSkip)) / float64(sampleRate)
		duration = uint32(math.Ceil(durationSeconds))
		fmt.Printf("Calculated Opus duration from granule: %f seconds (lastGranule=%d)\n",
			durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		fmt.Println("Warning: No valid granule position found, using estimation")
		durationEstimate := float64(len(data)) / 2000.0 // Very rough approximation
		duration = uint32(durationEstimate)
	}

	// Make sure we have a reasonable duration (at least 1 second, at most 300 seconds)
	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	// Generate waveform
	waveform = placeholderWaveform(duration)

	fmt.Printf("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes\n",
		len(data), duration, len(waveform))

	return duration, waveform, nil
}

// min returns the smaller of x or y
func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}

// placeholderWaveform generates a synthetic waveform for WhatsApp voice messages
// that appears natural with some variability based on the duration
func placeholderWaveform(duration uint32) []byte {
	// WhatsApp expects a 64-byte waveform for voice messages
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	// Seed the random number generator for consistent results with the same duration
	rand.Seed(int64(duration))

	// Create a more natural looking waveform with some patterns and variability
	// rather than completely random values

	// Base amplitude and frequency - longer messages get faster frequency
	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		// Position in the waveform (normalized 0-1)
		pos := float64(i) / float64(waveformLength)

		// Create a wave pattern with some randomness
		// Use multiple sine waves of different frequencies for more natural look
		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		// Add some randomness to make it look more natural
		val += (rand.Float64() - 0.5) * 15

		// Add some fade-in and fade-out effects
		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		// Center around 50 (typical voice baseline)
		val = val + 50

		// Ensure values stay within WhatsApp's expected range (0-100)
		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}

// stdoutIsTerminal reports whether stdout is a terminal (an interactive run) rather than a file or
// pipe (launchd writes stdout to the log file).
func stdoutIsTerminal() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
