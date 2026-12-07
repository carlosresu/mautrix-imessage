package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridge"
	"maunium.net/go/mautrix/bridge/bridgeconfig"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-imessage/config"
)

func withSharedSecret(cfg *config.Config) {
	cfg.Bridge.LoginSharedSecret = "shared-secret"
	cfg.Bridge.SyncDirectChatList = true
}

// setDoublePuppetToken gives the user a double puppet token without checking
// it, as a stored token that may have expired since.
func setDoublePuppetToken(t *testing.T, br *IMBridge, token string) *User {
	t.Helper()
	user := br.ensureUser()
	intent, err := user.newDoublePuppetIntent(token)
	if err != nil {
		t.Fatal(err)
	}
	user.AccessToken, user.DoublePuppetIntent = token, intent
	user.Update()
	return user
}

func loginsOf(hs *fakeHS) int { return hs.count(on("login"), succeeded) }

// Matrix events can arrive before Start has loaded the user (PR #36 stage 1
// hangs). GetIUser must load the user once, from any goroutine.
func TestPrimaryUserLoadsOnceUnderConcurrentLookups(t *testing.T) {
	t.Parallel()
	br, _, _ := newUnstartedTestBridge(t)
	br.markReady()
	const workers = 16
	primary, external := make([]bridge.User, workers), make([]bridge.User, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			primary[i] = br.GetIUser(testUser, true)
			external[i] = br.GetIUser("@bob:example.com", true)
		}()
	}
	wg.Wait()
	user := br.ensureUser()
	for i := range workers {
		if primary[i] != user || external[i] != external[0] {
			t.Fatalf("worker %d got a different user object", i)
		}
	}
	if !user.IsLoggedIn() || external[0].IsLoggedIn() || external[0].GetMXID() != "@bob:example.com" {
		t.Fatalf("unexpected users: primary logged in %v, external %+v", user.IsLoggedIn(), external[0])
	}
	if row := br.DB.User.GetByMXID(testUser); row == nil {
		t.Fatal("expected the primary user to be stored")
	}
	if got := br.GetIUser("@nobody:example.com", false); got != nil {
		t.Fatalf("expected no user for an unknown ID without create, got %+v", got)
	}
}

// Matrix handlers that arrive before Start finishes wait for it, and are
// dropped (seeing a blocked user) if the bridge stops first.
func TestReadyGate(t *testing.T) {
	t.Parallel()
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "ready", true: "stopped"}[stop], func(t *testing.T) {
			br, im, _ := newUnstartedTestBridge(t)
			portal := br.GetPortalByGUID("iMessage;-;+15551234567")
			users := make(chan bridge.User, 1)
			typed := make(chan struct{})
			go func() { users <- br.GetIUser(testUser, true) }()
			go func() {
				portal.HandleMatrixTyping([]id.UserID{testUser})
				close(typed)
			}()
			// Neither may load the user or send anything before the gate opens:
			// the stopped case checks that nothing ran at all.
			if stop {
				br.Stop()
			} else {
				startTestBridge(br)
			}
			br.markReady() // idempotent, and must not undo a stop
			var got bridge.User
			select {
			case got = <-users:
			case <-time.After(2 * time.Second):
				t.Fatal("GetIUser didn't return")
			}
			waitClosed(t, typed, "HandleMatrixTyping")
			if stop {
				if got.GetPermissionLevel() != bridgeconfig.PermissionLevelBlock || got.IsLoggedIn() || br.user != nil {
					t.Fatalf("expected a blocked user and no loaded user after stop, got %+v", got)
				}
				if typing := sentOf[SentTyping](im); len(typing) != 0 {
					t.Fatalf("expected no typing sent after stop, got %+v", typing)
				}
				if br.GetIUser(testUser, false) != nil {
					t.Fatal("expected no user without create after stop")
				}
				return
			}
			if got != br.user {
				t.Fatalf("expected the primary user, got %+v", got)
			}
			if typing := sentOf[SentTyping](im); len(typing) != 1 || !typing[0].Typing {
				t.Fatalf("expected the typing notification to reach iMessage, got %+v", typing)
			}
		})
	}
}

// Typing that arrives once the bridge is ready but before anything loaded the
// user loads it rather than reading a nil user.
func TestTypingLoadsUser(t *testing.T) {
	t.Parallel()
	br, im, _ := newUnstartedTestBridge(t)
	portal := br.GetPortalByGUID("iMessage;-;+15551234567")
	br.markReady()
	portal.HandleMatrixTyping([]id.UserID{testUser})
	if typing := sentOf[SentTyping](im); len(typing) != 1 || !typing[0].Typing || br.user == nil {
		t.Fatalf("expected typing sent with the user loaded, got %+v", typing)
	}
}

func TestGetSpaceRoomCreatesOneSpace(t *testing.T) {
	t.Parallel()
	br, _, hs := newTestBridge(t, withBridge(func(c *config.BridgeConfig) { c.PersonalFilteringSpaces = true }))
	entered, release := hs.gate(on("createRoom"))
	user := br.ensureUser()
	const workers = 8
	results := make([]id.RoomID, workers)
	var started, done sync.WaitGroup
	for i := range workers {
		started.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			started.Done()
			results[i] = user.GetSpaceRoom()
		}()
	}
	started.Wait()
	<-entered
	release()
	done.Wait()
	if n := hs.count(on("createRoom")); n != 1 {
		t.Fatalf("expected one space to be created, got %d", n)
	}
	for i, room := range results {
		if room == "" || room != results[0] {
			t.Fatalf("worker %d got space %q, want %q", i, room, results[0])
		}
	}
	if row := br.DB.User.GetByMXID(testUser); row.SpaceRoom != results[0] {
		t.Fatalf("expected the space to be stored, got %q", row.SpaceRoom)
	}
}

func TestDoublePuppetLoginAndLogout(t *testing.T) {
	t.Parallel()
	br, _, hs := newTestBridge(t, withSharedSecret)
	user := loginDoublePuppet(t, br, hs, "good-token")

	if err := user.SwitchCustomMXID("other-token", "@bob:example.com"); err == nil {
		t.Fatal("expected a token for another user to be rejected")
	}
	// A mistyped token fails without losing the working one.
	if err := user.SwitchCustomMXID("mistyped-token", testUser); err == nil {
		t.Fatal("expected an invalid token to be rejected")
	}
	if intent := user.CustomIntent(); intent == nil || intent.AccessToken != "good-token" {
		t.Fatalf("expected the working token to stay, got %+v", intent)
	}
	if row := br.DB.User.GetByMXID(testUser); row.AccessToken != "good-token" {
		t.Fatalf("expected the stored token to stay, got %q", row.AccessToken)
	}

	// Concurrent writes to the user row keep it consistent (run with -race).
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 20 {
			user.SetManagementRoom("!mgmt:example.com")
		}
	}()
	for range 10 {
		if err := user.SwitchCustomMXID("good-token", testUser); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	if row := br.DB.User.GetByMXID(testUser); row.AccessToken != "good-token" || row.ManagementRoom != "!mgmt:example.com" {
		t.Fatalf("inconsistent user row: %+v", row)
	}

	// logout-matrix clears the token, and a restart doesn't log back in with
	// the shared secret.
	if err := user.SwitchCustomMXID("", ""); err != nil {
		t.Fatal(err)
	}
	if user.CustomIntent() != nil || br.DB.User.GetByMXID(testUser).AccessToken != "" {
		t.Fatal("expected logout to clear the double puppet")
	}
	restarted := restartBridge(t, br, hs, withSharedSecret)
	restarted.ensureUser().initDoublePuppet()
	if restarted.ensureUser().CustomIntent() != nil || loginsOf(hs) != 0 {
		t.Fatalf("expected the logout to survive a restart, got %d logins", loginsOf(hs))
	}
}

func TestDoublePuppetRelogin(t *testing.T) {
	t.Parallel()
	t.Run("replaces the token and intent", func(t *testing.T) {
		br, _, hs := newTestBridge(t, withSharedSecret)
		user := setDoublePuppetToken(t, br, "dead-token")
		if !user.tryRelogin("dead-token", mautrix.MUnknownToken, "test") {
			t.Fatal("expected the relogin to succeed")
		}
		token := user.CustomIntent().AccessToken
		if token == "dead-token" || br.DB.User.GetByMXID(testUser).AccessToken != token {
			t.Fatalf("expected the new token %q to be used and stored", token)
		}
		if loginsOf(hs) != 1 {
			t.Fatalf("expected one login, got %d", loginsOf(hs))
		}
	})
	t.Run("concurrent failures log in once", func(t *testing.T) {
		br, _, hs := newTestBridge(t, withSharedSecret)
		user := setDoublePuppetToken(t, br, "dead-token")
		var wg sync.WaitGroup
		results := make([]bool, 8)
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = user.tryRelogin("dead-token", mautrix.MUnknownToken, "test")
			}()
		}
		wg.Wait()
		for i, ok := range results {
			if !ok {
				t.Fatalf("caller %d didn't get a usable token", i)
			}
		}
		if loginsOf(hs) != 1 {
			t.Fatalf("expected one login, got %d", loginsOf(hs))
		}
	})
	t.Run("not after logout", func(t *testing.T) {
		br, _, hs := newTestBridge(t, withSharedSecret)
		user := setDoublePuppetToken(t, br, "dead-token")
		if err := user.SwitchCustomMXID("", ""); err != nil {
			t.Fatal(err)
		}
		if user.tryRelogin("dead-token", mautrix.MUnknownToken, "test") || hs.count(on("login")) != 0 {
			t.Fatal("expected no relogin after a manual logout")
		}
	})
	t.Run("cooldown after a failed login", func(t *testing.T) {
		br, _, hs := newTestBridge(t, withSharedSecret)
		hs.fail(on("login"), http.StatusForbidden, "M_FORBIDDEN")
		user := setDoublePuppetToken(t, br, "dead-token")
		for range 5 {
			if user.tryRelogin("dead-token", mautrix.MUnknownToken, "test") {
				t.Fatal("expected the relogin to fail")
			}
		}
		if n := hs.count(on("login")); n != 1 {
			t.Fatalf("expected one login attempt during the cooldown, got %d", n)
		}
		user.doublePuppetSwitchLock.Lock()
		user.reloginFailedAt = user.reloginFailedAt.Add(-reloginFailureCooldown)
		user.doublePuppetSwitchLock.Unlock()
		user.tryRelogin("dead-token", mautrix.MUnknownToken, "test")
		if n := hs.count(on("login")); n != 2 {
			t.Fatalf("expected another attempt after the cooldown, got %d", n)
		}
	})
	t.Run("only for unknown tokens on the double puppet", func(t *testing.T) {
		br, _, hs := newTestBridge(t, withSharedSecret)
		user := setDoublePuppetToken(t, br, "dead-token")
		intent := user.CustomIntent()
		if user.refreshedDoublePuppetIntent(intent, mautrix.MForbidden, "test") != nil ||
			user.refreshedDoublePuppetIntent(br.Bot, mautrix.MUnknownToken, "test") != nil || hs.count(on("login")) != 0 {
			t.Fatal("expected no relogin for other errors or other intents")
		}
		got := user.refreshedDoublePuppetIntent(intent, fmt.Errorf("upload: %w", mautrix.MUnknownToken), "test")
		if got == nil || got.AccessToken == "dead-token" {
			t.Fatalf("expected a refreshed intent, got %+v", got)
		}
	})
}

// Sends and uploads made as the double puppet log in again and retry once
// when the token was invalidated.
func TestDoublePuppetRequestsRetryAfterRelogin(t *testing.T) {
	t.Parallel()
	sentWithNewToken := func(hs *fakeHS, route string) int {
		return hs.count(on(route), succeeded, func(r hsRequest) bool {
			return r.Actor == testUser && strings.HasPrefix(r.Token, "login-token-")
		})
	}
	t.Run("message", func(t *testing.T) {
		br, _, hs := newTestBridge(t, withSharedSecret)
		user := setDoublePuppetToken(t, br, "dead-token")
		portal := seedPortal(t, br, "iMessage;-;+15550001", "!room:example.com")
		if _, err := portal.sendMessage(user.CustomIntent(), event.EventMessage, &event.MessageEventContent{MsgType: event.MsgText, Body: "hi"}, nil, 1234); err != nil {
			t.Fatal(err)
		}
		if n := sentWithNewToken(hs, "send"); n != 1 {
			t.Fatalf("expected one send with the new token, got %d", n)
		}
	})
	t.Run("upload", func(t *testing.T) {
		br, _, hs := newTestBridge(t, withSharedSecret)
		user := setDoublePuppetToken(t, br, "dead-token")
		portal := seedPortal(t, br, "iMessage;-;+15550001", "!room:example.com")
		if _, err := portal.uploadMedia(user.CustomIntent(), mautrix.ReqUploadMedia{ContentBytes: []byte("data"), ContentType: "text/plain"}, "msg1"); err != nil {
			t.Fatal(err)
		}
		if n := sentWithNewToken(hs, "upload"); n != 1 {
			t.Fatalf("expected one upload with the new token, got %d", n)
		}
	})
	t.Run("async upload into the allocated MXC", func(t *testing.T) {
		br, _, hs := newTestBridge(t, withSharedSecret, func(cfg *config.Config) { cfg.Homeserver.AsyncMedia = true })
		hs.addToken("good-token", testUser)
		user := setDoublePuppetToken(t, br, "good-token")
		// The token expires right after the MXC is allocated.
		hs.afterOnce(on("create_mxc"), func(r hsRequest) { hs.revokeToken(r.Token) })
		portal := seedPortal(t, br, "iMessage;-;+15550001", "!room:example.com")
		mxc, err := portal.uploadMedia(user.CustomIntent(), mautrix.ReqUploadMedia{ContentBytes: []byte("data"), ContentType: "text/plain"}, "msg1")
		if err != nil {
			t.Fatal(err)
		}
		waitUntil(t, func() bool {
			return hs.count(on("upload"), succeeded, func(r hsRequest) bool { return r.Key == mxc.FileID && strings.HasPrefix(r.Token, "login-token-") }) == 1
		}, "the background upload into the allocated MXC with the new token")
	})
}

// dmap is an m.direct map keyed by handle, or by MXID for non-ghost users.
type dmap map[string][]id.RoomID

func (d dmap) resolve(br *IMBridge) map[id.UserID][]id.RoomID {
	if d == nil {
		return nil
	}
	out := make(map[id.UserID][]id.RoomID, len(d))
	for key, rooms := range d {
		if strings.HasPrefix(key, "@") {
			out[id.UserID(key)] = rooms
		} else {
			out[br.FormatPuppetMXID(key)] = rooms
		}
	}
	return out
}

func TestUpdateDirectChats(t *testing.T) {
	t.Parallel()
	isGet := func(r hsRequest) bool { return r.Method == http.MethodGet }
	isPut := func(r hsRequest) bool { return r.Method == http.MethodPut }
	cases := []struct {
		name     string
		token    string // "good-token" is valid; others are expired
		portals  map[string]id.RoomID
		existing dmap // nil means no m.direct yet
		setup    func(hs *fakeHS)
		updates  []dmap // nil entries are full resyncs from the portal table
		want     dmap   // nil means unchanged
		puts     int
		logins   int
	}{{
		name:  "full sync repairs the list from contact ghosts",
		token: "good-token",
		portals: map[string]id.RoomID{
			"iMessage;-;+15550001": "!imsg:example.com", "SMS;-;+15550001": "!sms:example.com",
			"iMessage;-;bob@example.com": "!bob:example.com", "iMessage;-;+15550002": "",
			"iMessage;+;chat123": "!group:example.com",
		},
		existing: dmap{"@friend:example.com": {"!human:example.com"}, "+15550001": {"!imsg:example.com"}, "+15559999": {"!old:example.com"}},
		updates:  []dmap{nil, nil},
		want: dmap{"@friend:example.com": {"!human:example.com"}, "+15550001": {"!imsg:example.com", "!sms:example.com"},
			"bob@example.com": {"!bob:example.com"}},
		puts: 1,
	}, {
		name:     "full sync with no portals writes nothing",
		token:    "good-token",
		existing: dmap{"+15550001": {"!dm1:example.com"}},
		updates:  []dmap{nil},
	}, {
		name:    "missing account data is created",
		token:   "good-token",
		updates: []dmap{{"+15550001": {"!dm1:example.com"}}},
		want:    dmap{"+15550001": {"!dm1:example.com"}},
		puts:    1,
	}, {
		name:     "an expired token is replaced and the update retried",
		token:    "dead-token",
		existing: dmap{},
		updates:  []dmap{{"+15550001": {"!dm1:example.com"}}},
		want:     dmap{"+15550001": {"!dm1:example.com"}},
		puts:     1,
		logins:   1,
	}, {
		name:     "hungryserv rejecting the PUT doesn't cause a relogin",
		token:    "good-token",
		existing: dmap{},
		setup: func(hs *fakeHS) {
			hs.fail(func(r hsRequest) bool { return on("account_data")(r) && isPut(r) }, http.StatusUnauthorized, "M_UNKNOWN_TOKEN")
		},
		updates: []dmap{{"+15550001": {"!dm1:example.com"}}},
	}, {
		name:     "a token that expires between GET and PUT is replaced",
		token:    "good-token",
		existing: dmap{},
		setup: func(hs *fakeHS) {
			hs.afterOnce(func(r hsRequest) bool { return on("account_data")(r) && isGet(r) }, func(r hsRequest) { hs.revokeToken(r.Token) })
		},
		updates: []dmap{{"+15550001": {"!dm1:example.com"}}},
		want:    dmap{"+15550001": {"!dm1:example.com"}},
		puts:    1,
		logins:  1,
	}, {
		name:    "incremental updates keep listed rooms",
		token:   "good-token",
		portals: map[string]id.RoomID{"iMessage;-;+15550001": "!imsg:example.com", "SMS;-;+15550001": "!sms:example.com"},
		updates: []dmap{nil, {"+15550001": {"!sms:example.com"}}, {"+15550001": {"!new:example.com"}}},
		want:    dmap{"+15550001": {"!imsg:example.com", "!sms:example.com", "!new:example.com"}},
		puts:    2,
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			br, _, hs := newTestBridge(t, withSharedSecret)
			hs.addToken("good-token", testUser)
			user := setDoublePuppetToken(t, br, tc.token)
			for guid, room := range tc.portals {
				row := br.DB.Portal.New()
				row.GUID, row.MXID = guid, room
				row.Insert(nil)
			}
			if tc.existing != nil {
				hs.setAccountData(testUser, "m.direct", tc.existing.resolve(br))
			}
			if tc.setup != nil {
				tc.setup(hs)
			}
			for _, update := range tc.updates {
				user.UpdateDirectChats(update.resolve(br))
			}

			if n := hs.count(on("account_data"), isPut, succeeded); n != tc.puts {
				t.Fatalf("expected %d m.direct writes, got %d", tc.puts, n)
			}
			if n := loginsOf(hs); n != tc.logins {
				t.Fatalf("expected %d logins, got %d", tc.logins, n)
			}
			if tc.want != nil {
				var got map[id.UserID][]id.RoomID
				if err := json.Unmarshal(hs.accountDataOf(testUser, "m.direct"), &got); err != nil {
					t.Fatal(err)
				}
				if !directChatsEqual(got, tc.want.resolve(br)) {
					t.Fatalf("m.direct = %v, want %v", got, tc.want.resolve(br))
				}
			}
			if tc.logins > 0 {
				token := user.CustomIntent().AccessToken
				if !strings.HasPrefix(token, "login-token-") || br.DB.User.GetByMXID(testUser).AccessToken != token {
					t.Fatalf("expected the new token to be used and stored, got %q", token)
				}
			}
		})
	}
	t.Run("the rejected PUT is rechecked once", func(t *testing.T) {
		br, _, hs := newTestBridge(t, withSharedSecret)
		hs.addToken("good-token", testUser)
		user := setDoublePuppetToken(t, br, "good-token")
		hs.setAccountData(testUser, "m.direct", map[string]any{})
		hs.fail(func(r hsRequest) bool { return on("account_data")(r) && isPut(r) }, http.StatusUnauthorized, "M_UNKNOWN_TOKEN")
		user.UpdateDirectChats(dmap{"+15550001": {"!dm1:example.com"}}.resolve(br))
		if gets := hs.count(on("account_data"), isGet); gets != 2 || user.CustomIntent().AccessToken != "good-token" {
			t.Fatalf("expected one recheck GET and the token kept, got %d GETs", gets)
		}
	})
}

// logout-matrix waits for an in-progress m.direct update, so no write uses
// the old token after logout returns.
func TestUpdateDirectChatsFinishesBeforeLogout(t *testing.T) {
	t.Parallel()
	br, _, hs := newTestBridge(t, withSharedSecret)
	user := loginDoublePuppet(t, br, hs, "good-token")
	hs.setAccountData(testUser, "m.direct", map[string][]id.RoomID{"@other:example.com": {"!other:example.com"}})
	entered, release := hs.gate(func(r hsRequest) bool { return on("account_data")(r) && r.Method == http.MethodGet })

	updated := make(chan struct{})
	go func() {
		defer close(updated)
		user.UpdateDirectChats(map[id.UserID][]id.RoomID{"@imessage_1:example.com": {"!dm1:example.com"}})
	}()
	<-entered
	var wrote atomic.Bool
	hs.afterOnce(func(r hsRequest) bool { return on("account_data")(r) && r.Method == http.MethodPut }, func(hsRequest) { wrote.Store(true) })
	type result struct {
		err         error
		wroteBefore bool
	}
	loggedOut := make(chan result, 1)
	go func() {
		err := user.SwitchCustomMXID("", "")
		loggedOut <- result{err, wrote.Load()}
	}()
	// Release the update only once logout is parked on its lock. Nothing else
	// holds that lock, so without the update's read lock logout returns first.
	var res result
	for !waitingForLock("(*User).SwitchCustomMXID") {
		select {
		case res = <-loggedOut:
			t.Fatalf("logout returned while the m.direct update was in progress: %+v", res)
		default:
			runtime.Gosched()
		}
	}
	release()
	waitClosed(t, updated, "the m.direct update")
	if res = <-loggedOut; res.err != nil || !res.wroteBefore {
		t.Fatalf("expected logout after the update's write, got %+v", res)
	}
	if n := hs.count(on("account_data"), func(r hsRequest) bool { return r.Method == http.MethodPut }); n != 1 {
		t.Fatalf("expected the in-progress update to finish its write, got %d writes", n)
	}
	before := len(hs.log())
	user.UpdateDirectChats(map[id.UserID][]id.RoomID{"@imessage_2:example.com": {"!dm2:example.com"}})
	if after := len(hs.log()); after != before {
		t.Fatalf("expected no requests after logout, got %d", after-before)
	}
}

func TestParseCreateGroupArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in    string
		addrs []string
		msg   string
	}{
		{"+15551111111 alice@example.com -- Hello   everyone!", []string{"+15551111111", "alice@example.com"}, "Hello   everyone!"},
		{"+15551111111 +15552222222", []string{"+15551111111", "+15552222222"}, ""},
		{"+15551111111 +15552222222 --", []string{"+15551111111", "+15552222222"}, ""},
	} {
		addrs, msg := parseCreateGroupArgs(tc.in)
		if strings.Join(addrs, ",") != strings.Join(tc.addrs, ",") || msg != tc.msg {
			t.Errorf("parseCreateGroupArgs(%q) = %v, %q", tc.in, addrs, msg)
		}
	}
}

func TestEditGhostTargetRequiresUserOrRoom(t *testing.T) {
	t.Parallel()
	br, _, _ := newTestBridge(t)
	if _, err := br.WebsocketHandler.handleEditGhost("edit_ghost", EditGhostRequest{}); err == nil {
		t.Fatal("expected an error when neither user_id nor room_id is set")
	}
}
