package bluebubbles

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mau.fi/mautrix-imessage/imessage"
)

// serveChat serves chat as the only active chat, with msgs (oldest first) as
// its history and the last of them as its last message.
func serveChat(f *fakeBB, chat string, msgs ...Message) {
	last := msgs[len(msgs)-1]
	f.on("POST /api/v1/chat/query", reply(bbPage{
		Data: []Chat{{GUID: chat, LastMessage: &last}},
		Meta: PageMetadata{Total: 1, Limit: 1000, Count: 1},
	}))
	f.onChatMessages(chat, reply(bbPage{
		Data: msgs,
		Meta: PageMetadata{Total: int64(len(msgs)), Limit: 100, Count: int64(len(msgs))},
	}))
}

// page returns data as one page of total.
func page(data any, count, total, limit, offset int64) bbPage {
	return bbPage{Data: data, Meta: PageMetadata{Total: total, Limit: limit, Offset: offset, Count: count}}
}

// After a reconnect, catch-up bridges what was missed in every active chat,
// in order, skipping what the bridge already has.
func TestReconnectCatchUp(t *testing.T) {
	t.Parallel()
	const (
		chat    = "iMessage;-;+15551111111"
		anyChat = "any;-;+15552222222"
	)
	now := time.Now().UnixMilli()
	from := Handle{Address: "+15551111111", Service: "iMessage"}
	f := newFakeBB(t)
	f.addAttachment(Attachment{GUID: "att-missed"}, []byte("missed-bytes"))
	f.addAttachment(Attachment{GUID: "att-seen"}, []byte("seen-bytes"))
	bb, fb := f.connector()
	fb.messagesSince = map[string][]string{chat: {"msg-already-seen", "msg-seen-edited"}}
	bb.catchUpOverlap = 5 * time.Minute
	if err := bb.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bb.Stop)
	conn := f.nextConn(t)

	f.on("POST /api/v1/chat/query", reply(page([]Chat{
		{GUID: chat, LastMessage: &Message{GUID: "msg-missed", DateCreated: now}},
		{GUID: anyChat, LastMessage: &Message{GUID: "msg-newchat", DateCreated: now}},
	}, 2, 2, 1000, 0)))
	// Newest first, as BlueBubbles returns them.
	f.onChatMessages(chat, reply(page([]Message{
		{GUID: "msg-missed", DateCreated: now - 1000, Text: "missed while offline", Handle: from, Attachments: []Attachment{{GUID: "att-missed"}}},
		{GUID: "msg-seen-edited", DateCreated: now - 2000, DateEdited: now - 500, Text: "edited while offline", Handle: from},
		{GUID: "msg-already-seen", DateCreated: now - 3000, Text: "already bridged", Handle: from, Attachments: []Attachment{{GUID: "att-seen"}}},
	}, 3, 3, 100, 0)))
	f.onChatMessages(anyChat, reply(page([]Message{
		{GUID: "msg-newchat", DateCreated: now - 500, Text: "hello from an RCS chat", Handle: Handle{Address: "+15552222222", Service: "RCS"}},
	}, 1, 1, 100, 0)))
	conn.send("41")
	f.nextConn(t)

	var order []string
	got := map[string]imessage.Message{}
	for range 3 {
		msg, ok := recvMessage(bb, time.After(5*time.Second))
		if !ok {
			t.Fatalf("timed out waiting for catch-up, got %v", order)
		}
		t.Cleanup(func() { imessage.RemoveTempFiles(msg) })
		order = append(order, msg.Header().GUID)
		got[msg.Header().GUID] = msg
	}
	// Wait for the catch-up to finish.
	bb.catchUpMu.Lock()
	bb.catchUpMu.Unlock() //nolint:staticcheck // an empty critical section waits for the catch-up

	if !slices.Equal(order[:2], []string{"msg-seen-edited", "msg-missed"}) {
		t.Fatalf("expected chronological order, got %v", order)
	}
	if missed, _ := got["msg-missed"].(*imessage.Text); missed == nil || missed.ChatGUID != chat || len(missed.Attachments) != 1 {
		t.Fatalf("unexpected missed message %+v", got["msg-missed"])
	} else {
		localPath(t, missed.Attachments[0])
	}
	if edit, _ := got["msg-seen-edited"].(*imessage.Edit); edit == nil || edit.Body != "edited while offline" {
		t.Fatalf("expected the missed edit, got %+v", got["msg-seen-edited"])
	}
	if text, _ := got["msg-newchat"].(*imessage.Text); text == nil || text.ChatGUID != anyChat || text.Service != "RCS" {
		t.Fatalf("unexpected message in the new chat %+v", got["msg-newchat"])
	}
	if n := f.count("", "/api/v1/attachment/att-seen"); n != 0 {
		t.Fatalf("expected no download for the bridged message, got %d", n)
	}
	if h := bb.Health(); h.LastCatchUpAt.IsZero() || h.LastCatchUpChats != 2 || h.LastCatchUpMsgs != 3 || h.LastCatchUpErr != "" {
		t.Fatalf("unexpected catch-up health %+v", h)
	}
}

// Retractions and edits of messages older than the catch-up window are
// found through each chat's last message, and hydrated when the summary is
// partial.
func TestCatchUpFindsOldEditsAndRetractions(t *testing.T) {
	t.Parallel()
	now := time.Now()
	since := now.Add(-time.Minute)
	twoHoursAgo := now.Add(-2 * time.Hour).UnixMilli()
	tenMinsAgo := now.Add(-10 * time.Minute).UnixMilli()
	retracted := now.Add(-15 * time.Second).UnixMilli()
	handle := func(addr string) Handle { return Handle{Address: addr, Service: "iMessage"} }

	f := newFakeBB(t)
	f.on("POST /api/v1/chat/query", reply(page([]Chat{
		// A quiet chat whose 2-hour-old last message was retracted.
		{GUID: "iMessage;-;+15551000001", LastMessage: &Message{GUID: "old-retracted-last", DateCreated: twoHoursAgo, DateRetracted: retracted, Handle: handle("+15551000001"), Attachments: []Attachment{{GUID: "att-old"}}}},
		{GUID: "iMessage;-;+15551000002", LastMessage: &Message{GUID: "recent-normal", DateCreated: tenMinsAgo + 5000, Text: "still here", Handle: handle("+15551000002")}},
		// A partial last message, edited recently. Limit 0 mustn't paginate forever.
		{GUID: "iMessage;-;+15554445555", LastMessage: &Message{GUID: "old-edited-last", DateCreated: twoHoursAgo, DateEdited: now.Add(-10 * time.Second).UnixMilli(), Text: "partial"}},
	}, 3, 50, 0, 0)))
	f.onChatMessages("iMessage;-;+15551000001", reply(page([]Message{}, 0, 0, 100, 0)))
	f.onChatMessages("iMessage;-;+15554445555", reply(page([]Message{}, 0, 0, 100, 0)))
	f.onChatMessages("iMessage;-;+15551000002", reply(page([]Message{
		{GUID: "recent-normal", DateCreated: tenMinsAgo + 5000, Text: "still here", Handle: handle("+15551000002")},
		// Before the window, but within the edit lookback.
		{GUID: "prewindow-retracted", DateCreated: tenMinsAgo, DateRetracted: retracted, Handle: handle("+15551000002")},
	}, 2, 2, 100, 0)))
	f.on("GET /api/v1/message/old-edited-last", reply(Message{
		GUID: "old-edited-last", DateCreated: twoHoursAgo, DateEdited: now.Add(-10 * time.Second).UnixMilli(),
		Text: "full edited text", Handle: handle("+15554445555"), Chats: []Chat{{GUID: "iMessage;-;+15554445555"}},
	}))
	bb, _ := f.connector()
	bb.runReconnectCatchUp(since)

	got := map[string]imessage.Message{}
	for msg, ok := recvMessage(bb, nil); ok; msg, ok = recvMessage(bb, nil) {
		got[msg.Header().GUID] = msg
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 messages, got %v", got)
	}
	for guid, chat := range map[string]string{"old-retracted-last": "iMessage;-;+15551000001", "prewindow-retracted": "iMessage;-;+15551000002"} {
		if unsend, _ := got[guid].(*imessage.Unsend); unsend == nil || unsend.ChatGUID != chat {
			t.Errorf("expected %s recovered as an unsend, got %+v", guid, got[guid])
		}
	}
	if edit, _ := got["old-edited-last"].(*imessage.Edit); edit == nil || edit.Body != "full edited text" || edit.Sender.LocalID != "+15554445555" {
		t.Errorf("expected the hydrated edit, got %+v", got["old-edited-last"])
	}
	if n := f.count("POST", "/api/v1/chat/query"); n != 1 {
		t.Errorf("expected one chat page with limit 0, got %d", n)
	}
	if n := f.count("", "/api/v1/attachment/"); n != 0 {
		t.Errorf("expected no downloads for retracted messages, got %d", n)
	}
}

// Chat pagination stops at the first chat past the scan window.
func TestCatchUpStopsPaginatingAtOldChats(t *testing.T) {
	t.Parallel()
	now := time.Now()
	since := now.Add(-2 * time.Minute)
	last := func(guid string, age time.Duration) *Message {
		return &Message{GUID: guid, DateCreated: now.Add(-age).UnixMilli()}
	}
	f := newFakeBB(t)
	f.on("POST /api/v1/chat/query", func(req *bbRequest) (int, any) {
		var query ChatQueryRequest
		req.decode(t, &query)
		switch query.Offset {
		case 0:
			return http.StatusOK, page([]Chat{
				{GUID: "iMessage;-;+15550000001", LastMessage: last("m-recent", 30*time.Second)},
				{GUID: "iMessage;-;+15550000002", LastMessage: last("m-quiet", time.Hour)},
			}, 2, 6, 2, 0)
		case 2:
			retracted := last("m-2h-retracted", 2*time.Hour)
			retracted.DateRetracted = now.Add(-10 * time.Second).UnixMilli()
			return http.StatusOK, page([]Chat{
				{GUID: "iMessage;-;+15550000003", LastMessage: retracted},
				{GUID: "iMessage;-;+15550000004", LastMessage: last("m-48h-old", 48*time.Hour)},
			}, 2, 6, 2, 2)
		}
		return http.StatusInternalServerError, "should have stopped paginating"
	})
	bb, _ := f.connector()
	active, err := bb.getChatsWithActivityAfter(since, since.Add(-defaultEditRetractLookback))
	if err != nil {
		t.Fatal(err)
	}
	var guids []string
	for _, chat := range active {
		guids = append(guids, chat.GUID)
	}
	if n := f.count("POST", "/api/v1/chat/query"); n != 2 || !slices.Equal(guids, []string{"iMessage;-;+15550000001", "iMessage;-;+15550000003"}) {
		t.Fatalf("%d pages, active chats %v", n, guids)
	}
}

// An edit made during a month-long disconnect is caught up, but a live
// update for a month-old edit is only a status.
func TestCatchUpAfterLongDisconnect(t *testing.T) {
	t.Parallel()
	const chat = "iMessage;-;+15558889999"
	since := time.Now().Add(-31 * 24 * time.Hour)
	created, edited := since.Add(-5*time.Minute).UnixMilli(), since.Add(time.Minute).UnixMilli()
	f := newFakeBB(t)
	msg := Message{GUID: "msg-31d-edit", DateCreated: created, DateEdited: edited, Text: "edited during the outage", Handle: Handle{Address: "+15558889999", Service: "iMessage"}, Chats: []Chat{{GUID: chat}}}
	serveChat(f, chat, msg)
	bb, _ := f.connector()
	n, err := bb.catchUpChat(Chat{GUID: chat, LastMessage: &Message{GUID: msg.GUID, DateCreated: created, DateEdited: edited}}, since, since.Add(-defaultEditRetractLookback))
	if err != nil || n != 1 {
		t.Fatalf("catchUpChat: %d, %v", n, err)
	}
	if got := mustRecvMessage[*imessage.Edit](t, bb); got.GUID != msg.GUID || got.Body != msg.Text {
		t.Fatalf("unexpected edit %+v", got)
	}
	update(t, bb, Message{GUID: "msg-31d-unsolicited", IsFromMe: true, Text: "stale edit", DateCreated: created, DateEdited: edited, Chats: []Chat{{GUID: chat}}})
	noMessage(t, bb, "expected a month-old edit treated as a status")
}

// Backfill queries POST /api/v1/message/query without attachment conversion
// (which can take BlueBubbles minutes for photo-heavy history) and with the
// related data the bridge needs. It falls back to the queried chat when chat
// data is missing, returns oldest first, and doesn't paginate forever on
// limit 0.
func TestBackfillQueries(t *testing.T) {
	t.Parallel()
	f := newFakeBB(t)
	from := Handle{Address: "+15551234567", Service: "iMessage"}
	f.onChatMessages(dm, reply(page([]Message{
		{GUID: "m-2", DateCreated: 1700000002000, Text: "second", Handle: from},
		{GUID: "m-1", DateCreated: 1700000001000, Text: "first", Handle: from},
	}, 2, 10, 0, 0)))
	bb, _ := f.connector()
	msgs, err := bb.GetMessagesWithLimit(dm, 50)
	if err != nil || len(msgs) != 2 || msgs[0].Header().GUID != "m-1" || msgs[1].Header().GUID != "m-2" || msgs[0].Header().ChatGUID != dm {
		t.Fatalf("GetMessagesWithLimit: %+v, %v", msgs, err)
	}
	if msgs, err := bb.GetMessagesSinceDate(dm, time.UnixMilli(1700000000000)); err != nil || len(msgs) != 2 {
		t.Fatalf("GetMessagesSinceDate: %d, %v", len(msgs), err)
	}
	reqs := f.log("POST", "/api/v1/message/query")
	if len(reqs) != 2 || f.count("GET", "/api/v1/chat/") != 0 {
		t.Fatalf("expected one message query per call and no chat message GETs, got %d", len(reqs))
	}
	for i, req := range reqs {
		var body map[string]any
		req.decode(t, &body)
		if convert, ok := body["convertAttachments"]; !ok || convert != false {
			t.Errorf("query %d: convertAttachments = %v (set: %v), want false", i, convert, ok)
		}
		if body["chatGuid"] != dm || body["sort"] != "DESC" {
			t.Errorf("query %d: chatGuid %v sort %v", i, body["chatGuid"], body["sort"])
		}
		if _, ok := body["max"]; ok {
			t.Errorf("query %d: bridge-only max sent to BlueBubbles", i)
		}
		var with []string
		for _, w := range body["with"].([]any) {
			with = append(with, w.(string))
		}
		for _, want := range []string{"chat", "attachment", "attributedBody", "messageSummaryInfo", "payloadData"} {
			if !slices.Contains(with, want) {
				t.Errorf("query %d: with %q lacks %q", i, with, want)
			}
		}
		if slices.ContainsFunc(with, func(w string) bool { return w == "chat.participants" || strings.HasPrefix(w, "message.") }) {
			t.Errorf("query %d: with %q has participants or GET-style names", i, with)
		}
	}
	var first, second map[string]any
	reqs[0].decode(t, &first)
	reqs[1].decode(t, &second)
	if first["limit"] != float64(50) || first["after"] != nil {
		t.Errorf("GetMessagesWithLimit query: limit %v after %v", first["limit"], first["after"])
	}
	if second["after"] != float64(1700000000000) {
		t.Errorf("GetMessagesSinceDate query: after %v", second["after"])
	}
}

// The message query route 404s for chats without participant rows in
// chat.db. Backfill then retries with the chat's message route, using
// its "message."-prefixed names, so the history isn't lost.
func TestBackfillFallsBackToChatRoute(t *testing.T) {
	t.Parallel()
	const left = "iMessage;+;chat-left"
	f := newFakeBB(t)
	f.onChatMessages(left, fail(http.StatusNotFound, "Not Found"))
	f.on("GET /api/v1/chat/"+left+"/message", reply(page([]Message{
		{GUID: "m-kept", DateCreated: 1700000001000, Text: "still in chat.db", Handle: Handle{Address: "+15551234567", Service: "iMessage"}},
	}, 1, 1, 100, 0)))
	bb, _ := f.connector()
	msgs, err := bb.GetMessagesSinceDate(left, time.UnixMilli(1700000000000))
	if err != nil || len(msgs) != 1 || msgs[0].Header().GUID != "m-kept" {
		t.Fatalf("GetMessagesSinceDate: %+v, %v", msgs, err)
	}
	if n := f.count("POST", "/api/v1/message/query"); n != 1 {
		t.Fatalf("expected one message query before the fallback, got %d", n)
	}
	gets := f.log("GET", "/api/v1/chat/"+left+"/message")
	if len(gets) != 1 {
		t.Fatalf("expected one chat route request, got %d", len(gets))
	}
	q := gets[0].Query
	with := strings.Split(q.Get("with"), ",")
	for _, want := range []string{"chat", "attachment", "message.attributedBody", "message.messageSummaryInfo", "message.payloadData"} {
		if !slices.Contains(with, want) {
			t.Errorf("chat route with %q lacks %q", with, want)
		}
	}
	if q.Get("after") != "1700000000000" || q.Get("sort") != "DESC" || q.Get("limit") != "100" {
		t.Errorf("chat route query %v", q)
	}
}
