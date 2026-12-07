package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"maunium.net/go/maulogger/v2"
	"maunium.net/go/mautrix/bridge"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-imessage/imessage"
)

// decryptingCrypto mimics bridge.Crypto.Decrypt, which returns the event
// with its content already parsed. Other methods are not used here.
type decryptingCrypto struct {
	bridge.Crypto
	plaintext *event.Event
}

func (c *decryptingCrypto) Decrypt(*event.Event) (*event.Event, error) {
	return c.plaintext, nil
}

// convertReplyTo bridges an iMessage reply whose target is the Matrix event
// served by the fake homeserver as targetJSON, and returns the reply content.
func convertReplyTo(t *testing.T, targetJSON map[string]any, crypto bridge.Crypto) *event.MessageEventContent {
	t.Helper()
	const room = id.RoomID("!group:example.com")
	target := id.EventID(targetJSON["event_id"].(string))
	mxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/event/"+string(target)) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(targetJSON)
	}))
	t.Cleanup(mxSrv.Close)

	db := newContactSyncTestDB(t)
	br, _ := newContactSyncTestBridge(t, db, mxSrv.URL, nil)
	br.Crypto = crypto

	dbPortal := insertDBPortal(db, "iMessage;+;chat-reply", room, "Group", id.ContentURI{})
	dbMessage := db.Message.New()
	dbMessage.PortalGUID = dbPortal.GUID
	dbMessage.GUID = "target-guid"
	dbMessage.MXID = target
	dbMessage.Timestamp = time.Now().UnixMilli()
	dbMessage.Insert(nil)

	portal := &Portal{
		Portal:     dbPortal,
		bridge:     br,
		log:        maulogger.DefaultLogger,
		Identifier: imessage.ParseIdentifier(dbPortal.GUID),
	}
	parts := portal.convertiMessage(&imessage.Text{
		MessageHeader:  imessage.MessageHeader{GUID: "reply-guid", ChatGUID: dbPortal.GUID, Time: time.Now()},
		MessageContent: imessage.MessageContent{Body: "my reply"},
		ReplyTo:        &imessage.PartRef{GUID: "target-guid"},
	}, portal.MainIntent())
	if len(parts) != 1 {
		t.Fatalf("expected 1 converted part, got %d", len(parts))
	}
	content := parts[0].Content
	if content.RelatesTo == nil || content.RelatesTo.GetReplyTo() != target {
		t.Fatalf("expected reply relation to %s, got %+v", target, content.RelatesTo)
	}
	return content
}

func TestReplyToEncryptedMessageKeepsQuotedFallback(t *testing.T) {
	content := convertReplyTo(t, map[string]any{
		"event_id":         "$target",
		"room_id":          "!group:example.com",
		"sender":           "@alice:example.com",
		"type":             "m.room.encrypted",
		"origin_server_ts": time.Now().UnixMilli(),
		"content": map[string]any{
			"algorithm":  "m.megolm.v1.aes-sha2",
			"ciphertext": "opaque",
			"session_id": "session",
		},
	}, &decryptingCrypto{plaintext: &event.Event{
		ID:     "$target",
		RoomID: "!group:example.com",
		Sender: "@alice:example.com",
		Type:   event.EventMessage,
		Content: event.Content{Parsed: &event.MessageEventContent{
			MsgType: event.MsgText,
			Body:    "original text",
		}},
	}})
	if !strings.Contains(content.Body, "> <@alice:example.com> original text") {
		t.Errorf("expected quoted plain-text fallback, got body %q", content.Body)
	}
	if !strings.Contains(content.FormattedBody, "<mx-reply>") || !strings.Contains(content.FormattedBody, "original text") {
		t.Errorf("expected quoted HTML fallback, got formatted body %q", content.FormattedBody)
	}
}

// A target whose content doesn't parse still gets a quoted fallback naming
// its sender, as before errors from parsing were checked.
func TestReplyToUnparseableMessageKeepsQuotedFallback(t *testing.T) {
	content := convertReplyTo(t, map[string]any{
		"event_id":         "$target",
		"room_id":          "!group:example.com",
		"sender":           "@alice:example.com",
		"type":             "m.room.message",
		"origin_server_ts": time.Now().UnixMilli(),
		"content":          map[string]any{"msgtype": "m.text", "body": 42},
	}, nil)
	if !strings.Contains(content.Body, "> <@alice:example.com>") {
		t.Errorf("expected quoted plain-text fallback, got body %q", content.Body)
	}
	if !strings.Contains(content.FormattedBody, "<mx-reply>") {
		t.Errorf("expected quoted HTML fallback, got formatted body %q", content.FormattedBody)
	}
}
