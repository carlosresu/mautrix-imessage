package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	log "maunium.net/go/maulogger/v2"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/bridge/bridgeconfig"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-imessage/config"
	"go.mau.fi/mautrix-imessage/database"
	"go.mau.fi/mautrix-imessage/imessage"
)

// fakeCapsAPI returns capabilities that tests can swap concurrently.
type fakeCapsAPI struct {
	imessage.API
	mu   sync.Mutex
	caps imessage.Capabilities
}

func (f *fakeCapsAPI) Capabilities() imessage.Capabilities {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.caps
}

func (f *fakeCapsAPI) set(caps imessage.Capabilities) {
	f.mu.Lock()
	f.caps = caps
	f.mu.Unlock()
}

var (
	privateAPI  = imessage.Capabilities{Known: true, PrivateAPI: true}
	customEmoji = imessage.Capabilities{Known: true, PrivateAPI: true, CustomEmojiTapbacks: true}
	noPrivate   = imessage.Capabilities{Known: true}
)

func TestNewRoomFeatures(t *testing.T) {
	const on, off = supported, unsupported
	cases := []struct {
		name                     string
		caps                     imessage.Capabilities
		service                  string
		reply, reaction, caption supportLevel
		signals, classicOnly     bool
	}{
		{"iMessage with custom emoji", customEmoji, "iMessage", on, on, on, true, false},
		{"unified any;-; chat", customEmoji, "any", on, on, on, true, false},
		{"iMessage without custom emoji", privateAPI, "iMessage", on, on, on, true, true},
		{"RCS keeps receipts and typing", customEmoji, "RCS", off, on, off, true, true},
		{"SMS is conservative", customEmoji, "SMS", off, on, off, false, true},
		{"no private API", noPrivate, "iMessage", off, off, on, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoomFeatures(tc.caps, tc.service)
			if f.Reply != tc.reply || f.Edit != tc.reply || f.Delete != tc.reply || f.Reaction != tc.reaction {
				t.Errorf("reply/edit/delete/reaction = %d/%d/%d/%d, want %d/%d", f.Reply, f.Edit, f.Delete, f.Reaction, tc.reply, tc.reaction)
			}
			if f.File["m.image"].Caption != tc.caption {
				t.Errorf("caption = %d, want %d", f.File["m.image"].Caption, tc.caption)
			}
			if f.ReadReceipts != tc.signals || f.TypingNotifications != tc.signals {
				t.Errorf("receipts/typing = %v/%v, want %v", f.ReadReceipts, f.TypingNotifications, tc.signals)
			}
			if got := len(f.AllowedReactions) == len(imessage.ClassicTapbacks); got != tc.classicOnly {
				t.Errorf("allowed_reactions = %v, classicOnly want %v", f.AllowedReactions, tc.classicOnly)
			}
			if f.ReactionCount != 1 || f.CustomEmojiReactions {
				t.Errorf("reaction_count/custom_emoji_reactions = %d/%v", f.ReactionCount, f.CustomEmojiReactions)
			}
			raw, err := json.Marshal(f)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "allowed_reactions") == !tc.classicOnly {
				t.Errorf("allowed_reactions omitempty mismatch: %s", raw)
			}
		})
	}
	if newRoomFeatures(customEmoji, "iMessage").ID == newRoomFeatures(privateAPI, "iMessage").ID {
		t.Fatal("feature ID must change when features change")
	}
}

func TestPortalGetRoomFeaturesUsesEffectiveService(t *testing.T) {
	im := &fakeCapsAPI{caps: customEmoji}
	portal := &Portal{
		Portal:     &database.Portal{GUID: "any;-;+15551234567"},
		bridge:     &IMBridge{IM: im},
		Identifier: imessage.ParseIdentifier("any;-;+15551234567"),
	}
	if f := portal.getRoomFeatures(); f.Reply != supported || f.AllowedReactions != nil {
		t.Fatalf("unresolved any;-; should get full iMessage features, got %+v", f)
	}
	portal.noteMessageService("SMS")
	if f := portal.getRoomFeatures(); f.Reply != unsupported || f.ReadReceipts {
		t.Fatalf("any;-; resolved to SMS should get SMS features, got %+v", f)
	}
	im.set(imessage.Capabilities{})
	if f := portal.getRoomFeatures(); f != nil {
		t.Fatalf("unknown capabilities must not produce features, got %+v", f)
	}
}

// roomFeaturesHarness is a bridge with one group portal whose room feature
// state sends are recorded by a fake homeserver.
type roomFeaturesHarness struct {
	br     *IMBridge
	im     *fakeCapsAPI
	portal *Portal
	mu     sync.Mutex
	sent   []map[string]any // bodies of com.beeper.room_features PUTs
	keys   []string         // their state keys
	block  func()           // called before recording each PUT
	reject map[string]bool  // state keys whose PUT fails (after being recorded)
}

func newRoomFeaturesHarness(t *testing.T, caps imessage.Capabilities) *roomFeaturesHarness {
	t.Helper()
	h := &roomFeaturesHarness{im: &fakeCapsAPI{caps: caps}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/state/com.beeper.room_features") {
			if h.block != nil {
				h.block()
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_, key, _ := strings.Cut(r.URL.Path, "/state/com.beeper.room_features")
			h.mu.Lock()
			h.sent = append(h.sent, body)
			key = strings.TrimPrefix(key, "/")
			h.keys = append(h.keys, key)
			rejected := h.reject[key]
			h.mu.Unlock()
			if rejected {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN","error":"rejected"}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"event_id":"$evt"}`))
	}))
	t.Cleanup(srv.Close)

	rawDB, err := dbutil.NewWithDialect(filepath.Join(t.TempDir(), "rf.db"), "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	db := database.New(rawDB, log.DefaultLogger)
	if err = db.Upgrade(); err != nil {
		t.Fatal(err)
	}

	as := appservice.Create()
	as.HomeserverDomain = "example.com"
	as.Registration = &appservice.Registration{AppToken: "token"}
	as.StateStore.MarkRegistered("@bot:example.com")
	bot := as.NewIntentAPI("bot")
	if bot.Client, err = mautrix.NewClient(srv.URL, "@bot:example.com", "token"); err != nil {
		t.Fatal(err)
	}
	bot.UserID, bot.IsCustomPuppet = "@bot:example.com", true

	zlog := zerolog.Nop()
	h.br = &IMBridge{
		DB:            db,
		IM:            h.im,
		Config:        &config.Config{BaseConfig: &bridgeconfig.BaseConfig{}},
		portalsByGUID: make(map[string]*Portal),
		portalsByMXID: make(map[id.RoomID]*Portal),
		puppets:       make(map[string]*Puppet),
		ready:         make(chan struct{}),
		stop:          make(chan struct{}),
	}
	h.br.Log, h.br.ZLog, h.br.Bot = log.DefaultLogger, &zlog, bot
	h.br.markReady()

	dbPortal := db.Portal.New()
	dbPortal.GUID, dbPortal.MXID = "iMessage;+;chat1", "!room:example.com"
	dbPortal.Insert(nil)
	as.StateStore.SetMembership(dbPortal.MXID, bot.UserID, event.MembershipJoin)
	h.portal = &Portal{Portal: dbPortal, bridge: h.br, log: log.DefaultLogger, zlog: zlog, Identifier: imessage.ParseIdentifier(dbPortal.GUID)}
	h.br.portalsByGUID[dbPortal.GUID] = h.portal
	return h
}

func (h *roomFeaturesHarness) take() (bodies []map[string]any, keys []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	bodies, keys, h.sent, h.keys = h.sent, h.keys, nil, nil
	return bodies, keys
}

func TestRoomFeaturesPublishCacheAndRepublish(t *testing.T) {
	h := newRoomFeaturesHarness(t, imessage.Capabilities{})

	h.br.OnCapabilitiesChanged()
	if sent, _ := h.take(); len(sent) != 0 {
		t.Fatalf("unknown capabilities must not publish, got %+v", sent)
	}

	h.im.set(customEmoji)
	h.br.OnCapabilitiesChanged()
	sent, keys := h.take()
	if len(sent) != 2 || sent[0]["edit"] != float64(supported) || keys[0] != h.portal.getBridgeInfoStateKey() || keys[1] != "" {
		t.Fatalf("expected full features under bridge-info and empty keys, got keys=%q %+v", keys, sent)
	}

	h.br.OnCapabilitiesChanged()
	if sent, _ = h.take(); len(sent) != 0 {
		t.Fatalf("unchanged features must be cached, got %+v", sent)
	}

	h.im.set(noPrivate)
	h.portal.UpdateRoomFeatures()
	if sent, _ = h.take(); len(sent) != 2 || sent[0]["edit"] != float64(unsupported) {
		t.Fatalf("expected republish after private API loss, got %+v", sent)
	}

	// Re-identifying the chat moves the m.bridge state key; the unchanged
	// payload must still be written under the new key.
	h.portal.GUID = "iMessage;+;chat2"
	h.portal.Identifier = imessage.ParseIdentifier(h.portal.GUID)
	h.portal.UpdateRoomFeatures()
	if sent, keys = h.take(); len(sent) != 2 || keys[0] != h.portal.getBridgeInfoStateKey() {
		t.Fatalf("expected republish under new state key %q, got keys=%q", h.portal.getBridgeInfoStateKey(), keys)
	}
}

func TestCacheInitialRoomFeaturesReconciles(t *testing.T) {
	h := newRoomFeaturesHarness(t, customEmoji)
	key := h.portal.getBridgeInfoStateKey()

	// Features sent in createRoom match the current ones: nothing to publish.
	h.portal.cacheInitialRoomFeatures(key, h.portal.getRoomFeatures())
	if sent, _ := h.take(); len(sent) != 0 {
		t.Fatalf("expected no publish when createRoom already carried current features, got %+v", sent)
	}

	// Capabilities became known while createRoom was in flight: the request
	// carried no features, so they must be published now.
	h2 := newRoomFeaturesHarness(t, customEmoji)
	h2.portal.cacheInitialRoomFeatures(h2.portal.getBridgeInfoStateKey(), nil)
	if sent, _ := h2.take(); len(sent) != 2 {
		t.Fatalf("expected features published after createRoom without them, got %+v", sent)
	}
}

func TestAddBackfillToDBRejectsShortBatchResponse(t *testing.T) {
	h := newRoomFeaturesHarness(t, noPrivate)
	h.br.DB.RawDB.SetMaxOpenConns(1)
	h.portal.addBackfillToDB(make([]messageWithIndex, 2), []id.EventID{"$only-one"})
	// A leaked transaction would hold the only connection and block here.
	if _, err := h.br.DB.Exec("SELECT 1"); err != nil {
		t.Fatal(err)
	}
}

func TestRoomFeaturesCoalescedRefreshConverges(t *testing.T) {
	h := newRoomFeaturesHarness(t, noPrivate)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.block = func() { once.Do(func() { close(started); <-release }) }

	done := make(chan struct{})
	go func() { defer close(done); h.br.OnCapabilitiesChanged() }()
	<-started
	h.im.set(customEmoji)
	h.br.OnCapabilitiesChanged() // coalesces into the running refresh
	close(release)
	<-done

	sent, _ := h.take()
	if last := sent[len(sent)-1]; last["edit"] != float64(supported) {
		t.Fatalf("final published features must reflect latest capabilities, got %+v", last)
	}
}

func TestRoomFeaturesWritesEveryKeyAndRetriesFailures(t *testing.T) {
	h := newRoomFeaturesHarness(t, customEmoji)
	bridgeKey := h.portal.getBridgeInfoStateKey()
	h.mu.Lock()
	h.reject = map[string]bool{bridgeKey: true}
	h.mu.Unlock()

	// The m.bridge key fails; the empty key Beeper Android reads must still be written.
	h.portal.UpdateRoomFeatures()
	if _, keys := h.take(); len(keys) != 2 || keys[0] != bridgeKey || keys[1] != "" {
		t.Fatalf("expected attempts under both keys, got %q", keys)
	}

	// A partial failure must not be cached: the next update retries both keys.
	h.mu.Lock()
	h.reject = nil
	h.mu.Unlock()
	h.portal.UpdateRoomFeatures()
	if _, keys := h.take(); len(keys) != 2 {
		t.Fatalf("expected retry of both keys after partial failure, got %q", keys)
	}
	h.portal.UpdateRoomFeatures()
	if _, keys := h.take(); len(keys) != 0 {
		t.Fatalf("expected cached no-op after both writes succeeded, got %q", keys)
	}
}
