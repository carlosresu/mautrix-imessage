package bluebubbles

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-imessage/imessage"
)

// A message linked to an SMS and an iMessage chat with the same person, each
// with its own group ID.
const (
	multiSMS         = "SMS;-;+15551234567"
	multiIMessage    = "iMessage;-;+15551234567"
	multiRCS         = "RCS;-;+15551234567"
	multiSMSGroup    = "sms-group-id"
	multiIMsgGroup   = "imessage-group-id"
	multiRCSGroup    = "rcs-group-id"
	queriedGroup     = "queried-group-id"
	multiChatLogLine = "Message is linked to several chats"
)

// queryChatPaths gets raw as the only message of the queried chat through
// history ("history") or reconnect catch-up ("catch-up"), and returns what
// the path bridges.
var queryChatPaths = map[string]func(t *testing.T, queried Chat, raw Message) imessage.Message{
	"history": func(t *testing.T, queried Chat, raw Message) imessage.Message {
		t.Helper()
		f := newFakeBB(t)
		f.onChatMessages(queried.GUID, reply(page([]Message{raw}, 1, 1, 100, 0)))
		bb, _ := f.connector()
		msgs, err := bb.GetMessagesWithLimit(queried.GUID, 50)
		if err != nil || len(msgs) != 1 {
			t.Fatalf("GetMessagesWithLimit: %+v, %v", msgs, err)
		}
		return msgs[0]
	},
	"catch-up": func(t *testing.T, queried Chat, raw Message) imessage.Message {
		t.Helper()
		f := newFakeBB(t)
		f.onChatMessages(queried.GUID, reply(page([]Message{raw}, 1, 1, 100, 0)))
		bb, _ := f.connector()
		since := time.UnixMilli(raw.DateCreated).Add(-time.Minute)
		queried.LastMessage = &raw
		if n, err := bb.catchUpChat(queried, since, since.Add(-defaultEditRetractLookback)); err != nil || n != 1 {
			t.Fatalf("catchUpChat: %d, %v", n, err)
		}
		msg, ok := recvMessage(bb, nil)
		if !ok {
			t.Fatal("expected a catch-up message")
		}
		return msg
	},
}

func multiChatMessage(guid string, chats ...Chat) Message {
	return Message{
		GUID: guid, DateCreated: time.Now().Add(-10 * time.Second).UnixMilli(), Text: "hello",
		Handle: Handle{Address: "+15551234567", Service: "iMessage"}, Chats: chats,
	}
}

// History and catch-up route a message by the chat they queried when it is
// listed, by the first listed chat when it isn't, and by the queried chat
// when none is listed.
func TestQueriedChatPreferred(t *testing.T) {
	t.Parallel()
	sms := Chat{GUID: multiSMS, GroupID: multiSMSGroup}
	imsg := Chat{GUID: multiIMessage, GroupID: multiIMsgGroup}
	rcs := Chat{GUID: multiRCS, GroupID: multiRCSGroup}
	cases := map[string]struct {
		queried  Chat
		chats    []Chat
		wantChat string
		// wantThread is the expected thread ID by path.
		wantThread map[string]string
	}{
		"listed second": {
			queried: Chat{GUID: multiIMessage, GroupID: queriedGroup}, chats: []Chat{sms, imsg},
			wantChat: multiIMessage, wantThread: map[string]string{"history": multiIMsgGroup, "catch-up": multiIMsgGroup},
		},
		"listed first": {
			queried: Chat{GUID: multiSMS, GroupID: queriedGroup}, chats: []Chat{sms, imsg},
			wantChat: multiSMS, wantThread: map[string]string{"history": multiSMSGroup, "catch-up": multiSMSGroup},
		},
		"not listed": {
			queried: Chat{GUID: multiIMessage, GroupID: queriedGroup}, chats: []Chat{sms, rcs},
			wantChat: multiSMS, wantThread: map[string]string{"history": multiSMSGroup, "catch-up": multiSMSGroup},
		},
		// History has only the queried GUID; catch-up has the chat's group ID too.
		"none listed": {
			queried: Chat{GUID: multiIMessage, GroupID: queriedGroup}, chats: nil,
			wantChat: multiIMessage, wantThread: map[string]string{"history": "", "catch-up": queriedGroup},
		},
	}
	for name, tc := range cases {
		for path, get := range queryChatPaths {
			t.Run(name+"/"+path, func(t *testing.T) {
				t.Parallel()
				raw := multiChatMessage("multi-"+strings.ReplaceAll(name, " ", "-"), tc.chats...)
				h := get(t, tc.queried, raw).Header()
				if h.ChatGUID != tc.wantChat || h.ThreadID != tc.wantThread[path] {
					t.Fatalf("got chat %q thread %q, want %q and %q", h.ChatGUID, h.ThreadID, tc.wantChat, tc.wantThread[path])
				}
			})
		}
	}
}

// Catch-up's separately fetched last message (an edit or unsend of a message
// older than the query) is routed by the queried chat too.
func TestCatchUpLastMessagePrefersQueriedChat(t *testing.T) {
	t.Parallel()
	now := time.Now()
	since := now.Add(-time.Minute)
	created, changed := now.Add(-2*time.Hour).UnixMilli(), now.Add(-10*time.Second).UnixMilli()
	cases := map[string]struct {
		full  Message
		check func(msg imessage.Message) bool
	}{
		"edit": {
			full:  Message{Text: "edited", DateEdited: changed},
			check: func(msg imessage.Message) bool { e, _ := msg.(*imessage.Edit); return e != nil && e.Body == "edited" },
		},
		"unsend": {
			full:  Message{DateRetracted: changed},
			check: func(msg imessage.Message) bool { u, _ := msg.(*imessage.Unsend); return u != nil },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			guid := "old-last-" + name
			full := tc.full
			full.GUID, full.DateCreated = guid, created
			full.Handle = Handle{Address: "+15551234567", Service: "iMessage"}
			full.Chats = []Chat{{GUID: multiSMS, GroupID: multiSMSGroup}, {GUID: multiIMessage, GroupID: multiIMsgGroup}}
			f := newFakeBB(t)
			f.onChatMessages(multiIMessage, reply(page([]Message{}, 0, 0, 100, 0)))
			f.onMessageLookup(guid, reply(page([]Message{full}, 1, 1, 1, 0)))
			bb, _ := f.connector()
			partial := &Message{GUID: guid, DateCreated: created, DateEdited: full.DateEdited, DateRetracted: full.DateRetracted}
			queried := Chat{GUID: multiIMessage, GroupID: queriedGroup, LastMessage: partial}
			if n, err := bb.catchUpChat(queried, since, since.Add(-defaultEditRetractLookback)); err != nil || n != 1 {
				t.Fatalf("catchUpChat: %d, %v", n, err)
			}
			msg, ok := recvMessage(bb, nil)
			if !ok || !tc.check(msg) {
				t.Fatalf("expected the %s, got %+v", name, msg)
			}
			if h := msg.Header(); h.ChatGUID != multiIMessage || h.ThreadID != multiIMsgGroup {
				t.Fatalf("got chat %q thread %q, want the iMessage chat", h.ChatGUID, h.ThreadID)
			}
		})
	}
}

// When both listed chats are queried (they are distinct portals), each gets
// the message in its own chat. A repeat in one portal isn't replayed.
func TestMultiChatMessageInBothPortals(t *testing.T) {
	t.Parallel()
	raw := multiChatMessage("in-both", Chat{GUID: multiSMS, GroupID: multiSMSGroup}, Chat{GUID: multiIMessage, GroupID: multiIMsgGroup})
	f := newFakeBB(t)
	f.onChatMessages(multiSMS, reply(page([]Message{raw}, 1, 1, 100, 0)))
	f.onChatMessages(multiIMessage, reply(page([]Message{raw}, 1, 1, 100, 0)))
	bb, fb := f.connector()
	since := time.UnixMilli(raw.DateCreated).Add(-time.Minute)
	lookback := since.Add(-defaultEditRetractLookback)

	for _, chat := range []Chat{{GUID: multiSMS, GroupID: multiSMSGroup}, {GUID: multiIMessage, GroupID: multiIMsgGroup}} {
		chat.LastMessage = &raw
		if n, err := bb.catchUpChat(chat, since, lookback); err != nil || n != 1 {
			t.Fatalf("catchUpChat %s: %d, %v", chat.GUID, n, err)
		}
		msg, ok := recvMessage(bb, nil)
		if !ok {
			t.Fatalf("expected the message in %s", chat.GUID)
		}
		if h := msg.Header(); h.ChatGUID != chat.GUID || h.ThreadID != chat.GroupID {
			t.Fatalf("queried %s, got chat %q thread %q", chat.GUID, h.ChatGUID, h.ThreadID)
		}
		history, err := bb.GetMessagesWithLimit(chat.GUID, 50)
		if err != nil || len(history) != 1 || history[0].Header().ChatGUID != chat.GUID {
			t.Fatalf("history of %s: %+v, %v", chat.GUID, history, err)
		}
	}

	// The iMessage portal has it now; a repeat catch-up there skips it
	// without logging it again.
	var logs bytes.Buffer
	bb.log = zerolog.New(&logs).Level(zerolog.DebugLevel)
	fb.mu.Lock()
	fb.messagesSince = map[string][]string{multiIMessage: {raw.GUID}}
	fb.mu.Unlock()
	chat := Chat{GUID: multiIMessage, GroupID: multiIMsgGroup, LastMessage: &raw}
	if n, err := bb.catchUpChat(chat, since, lookback); err != nil || n != 0 {
		t.Fatalf("repeat catchUpChat: %d, %v", n, err)
	}
	if msg, ok := recvMessage(bb, nil); ok {
		t.Fatalf("expected no repeat, got %+v", msg)
	}
	if strings.Contains(logs.String(), multiChatLogLine) {
		t.Fatalf("expected no multi-chat log line for the skipped repeat:\n%s", logs.String())
	}
}

// A message linked to several chats logs one debug line naming them and the
// chosen one. Single-chat messages and Fitness breadcrumb rows log none.
func TestMultiChatMessageLogged(t *testing.T) {
	t.Parallel()
	multi := multiChatMessage("multi", Chat{GUID: multiSMS}, Chat{GUID: multiIMessage})
	single := multiChatMessage("single", Chat{GUID: multiIMessage})
	crumb := breadcrumbRow("crumb", "reply", fitnessWorkout)
	crumb.Chats = []Chat{{GUID: multiSMS}, {GUID: multiIMessage}}
	f := newFakeBB(t)
	f.onChatMessages(multiIMessage, reply(page([]Message{multi, single, crumb}, 3, 3, 100, 0)))
	bb, _ := f.connector()
	var logs bytes.Buffer
	bb.log = zerolog.New(&logs).Level(zerolog.DebugLevel)
	if msgs, err := bb.GetMessagesWithLimit(multiIMessage, 50); err != nil || len(msgs) != 2 {
		t.Fatalf("GetMessagesWithLimit: %+v, %v", msgs, err)
	}

	type line struct {
		Level       string   `json:"level"`
		Message     string   `json:"message"`
		GUID        string   `json:"guid"`
		ListedChats []string `json:"listedChats"`
		QueriedChat string   `json:"queriedChat"`
		ChosenChat  string   `json:"chosenChat"`
	}
	var got []line
	for _, raw := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var l line
		if err := json.Unmarshal(raw, &l); err != nil {
			t.Fatalf("decode log line %s: %v", raw, err)
		}
		if l.Message == multiChatLogLine {
			got = append(got, l)
		}
	}
	if len(got) != 1 {
		t.Fatalf("expected one multi-chat log line, got %+v\n%s", got, logs.String())
	}
	l := got[0]
	if l.Level != "debug" || l.GUID != "multi" || !slices.Equal(l.ListedChats, []string{multiSMS, multiIMessage}) ||
		l.QueriedChat != multiIMessage || l.ChosenChat != multiIMessage {
		t.Fatalf("unexpected log line %+v", l)
	}
}
