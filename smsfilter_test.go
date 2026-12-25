package main

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-imessage/config"
	"go.mau.fi/mautrix-imessage/database"
	"go.mau.fi/mautrix-imessage/imessage"
)

const (
	shortCode    = "22395"
	filteredCode = shortCode + "(smsft)"
)

// filteredRoom is a DM room made before ghosts ignored SMS filter suffixes:
// the suffixed ghost created it, and the bot was only invited.
type filteredRoom struct {
	br         *IMBridge
	im         *fakeIM
	hs         *fakeHS
	portal     *Portal
	ghost, old id.UserID
}

func newFilteredRoom(t *testing.T, opts ...func(*config.Config)) *filteredRoom {
	t.Helper()
	br, im, hs := newTestBridge(t, append(opts, withPortalMetaAlways)...)
	r := &filteredRoom{br: br, im: im, hs: hs, ghost: br.FormatPuppetMXID(shortCode), old: br.FormatPuppetMXID(filteredCode)}
	row := br.DB.Puppet.New()
	row.ID, row.Displayname = filteredCode, filteredCode
	row.Insert()
	r.portal = seedPortal(t, br, "SMS;-;"+filteredCode, room)
	r.portal.Name = filteredCode
	r.portal.Update(nil)
	setJoined(hs, room, r.old, map[string]any{"membership": "join"})
	setJoined(hs, room, testUser, map[string]any{"membership": "join"})
	setJoined(hs, room, hsBot, map[string]any{"membership": "invite"})
	hs.setState(room, "m.room.name", "", map[string]any{"name": filteredCode})
	hs.setState(room, "m.room.power_levels", "", map[string]any{
		"users": map[string]any{string(r.old): 100, string(hsBot): 100}, "state_default": 99, "invite": 99,
	})
	// Like a real homeserver, refuse users who aren't in the room. Rules are
	// matched with the homeserver locked.
	hs.fail(func(req hsRequest) bool {
		if req.Room != room {
			return false
		}
		membership := decodeJSON(hs.room(room).state[[2]string{"m.room.member", string(req.Actor)}])["membership"]
		return membership != "join" && (req.Route != "join" || membership != "invite")
	}, http.StatusForbidden, "M_FORBIDDEN")
	return r
}

func (r *filteredRoom) startup() {
	r.br.StartupSync()
	r.br.background.Wait()
}

func (r *filteredRoom) membership(user id.UserID) any {
	return r.hs.state(room, "m.room.member", string(user))["membership"]
}

func (r *filteredRoom) level(user id.UserID) any {
	return r.hs.state(room, "m.room.power_levels", "")["users"].(map[string]any)[string(user)]
}

func (r *filteredRoom) expectHandedOver(t *testing.T, name string) {
	t.Helper()
	if stored := r.br.DB.Portal.GetByMXID(room); stored == nil {
		t.Fatal("expected the portal to survive")
	} else if stored.Name != name {
		t.Errorf("expected the portal to be named %q, got %q", name, stored.Name)
	}
	if got := r.hs.state(room, "m.room.name", "")["name"]; got != name {
		t.Errorf("expected the room to be named %q, got %q", name, got)
	}
	if ghost, old := r.membership(r.ghost), r.membership(r.old); ghost != "join" || old != "leave" {
		t.Errorf("expected the plain ghost to replace the suffixed one, got memberships %v and %v", ghost, old)
	}
	if level := r.level(r.ghost); level != float64(100) {
		t.Errorf("expected the plain ghost to have power level 100, got %v", level)
	}
}

var putPowerLevels = func(req hsRequest) bool { return on("state", "m.room.power_levels")(req) && isPut(req) }

// Every filter category of a sender shares the plain handle's ghost and
// contact, including in new rooms (issue #66).
func TestFilteredSenderSharesGhost(t *testing.T) {
	t.Parallel()
	br, im, _ := newTestBridge(t)
	im.setContact(shortCode, &imessage.Contact{FirstName: "Bank"})
	plain := br.GetPuppetByLocalID(shortCode)
	for _, handle := range []string{filteredCode, shortCode + "(smsft_fi)", shortCode + "(smsft)(smsft)"} {
		if br.GetPuppetByLocalID(handle) != plain || br.GetPuppetByMXID(br.FormatPuppetMXID(handle)) != plain {
			t.Errorf("expected %s to use the plain ghost", handle)
		}
	}
	portal := br.GetPortalByGUID("SMS;-;" + filteredCode)
	if err := portal.CreateMatrixRoom(nil, nil); err != nil {
		t.Fatal(err)
	}
	if portal.GUID != "SMS;-;"+filteredCode || portal.Name != "Bank" || portal.MainIntent().UserID != plain.MXID {
		t.Errorf("expected a room for the filtered chat named after the contact, got %q %q %q", portal.GUID, portal.Name, portal.MainIntent().UserID)
	}
}

// Startup moves an existing suffixed room to the plain ghost before anything
// can take the plain ghost's 403 for a deleted room.
func TestStartupHandsOverFilteredRoom(t *testing.T) {
	t.Parallel()
	t.Run("short code without a contact", func(t *testing.T) {
		t.Parallel()
		r := newFilteredRoom(t)
		r.startup()
		r.expectHandedOver(t, shortCode)
		log := r.hs.log(succeeded, func(req hsRequest) bool { return putPowerLevels(req) || on("leave")(req) })
		if len(log) != 2 || log[0].Route != "state" || log[1].Actor != r.old {
			t.Errorf("expected the suffixed ghost to leave after the power level grant, got %+v", log)
		}
		r.startup()
		r.expectHandedOver(t, shortCode)
		if n := r.hs.count(putPowerLevels) + r.hs.count(on("leave")) + r.hs.count(on("invite")); n != 3 {
			t.Errorf("expected nothing left to hand over on the next start, got %d requests in total", n)
		}
	})
	t.Run("unchanged plain ghost with a contact", func(t *testing.T) {
		t.Parallel()
		r := newFilteredRoom(t)
		avatar := id.MustParseContentURI("mxc://example.com/bank")
		r.im.setContact(shortCode, &imessage.Contact{FirstName: "Bank"})
		seedPuppet(r.br, shortCode, "Bank", avatar)
		r.startup()
		r.expectHandedOver(t, "Bank")
		if got := r.hs.state(room, "m.room.avatar", "")["url"]; got != avatar.String() {
			t.Errorf("expected the room to take the plain ghost's avatar, got %v", got)
		}
	})
	t.Run("bot can't grant power", func(t *testing.T) {
		t.Parallel()
		r := newFilteredRoom(t)
		r.hs.fail(func(req hsRequest) bool { return putPowerLevels(req) && req.Actor == hsBot }, http.StatusForbidden, "M_FORBIDDEN")
		r.startup()
		r.expectHandedOver(t, shortCode)
	})
	t.Run("bot can't invite", func(t *testing.T) {
		t.Parallel()
		r := newFilteredRoom(t)
		r.hs.fail(func(req hsRequest) bool { return on("invite")(req) && req.Actor == hsBot }, http.StatusForbidden, "M_FORBIDDEN")
		r.startup()
		r.expectHandedOver(t, shortCode)
	})
	for name, step := range map[string]func(hsRequest) bool{"invite": on("invite"), "power levels": putPowerLevels} {
		t.Run("retries after a failure: "+name, func(t *testing.T) {
			t.Parallel()
			r := newFilteredRoom(t)
			unfail := r.hs.fail(step, http.StatusForbidden, "M_FORBIDDEN")
			r.startup()
			if r.br.DB.Portal.GetByMXID(room) == nil {
				t.Fatal("expected the portal to survive a failed handover")
			}
			if got := r.membership(r.old); got != "join" {
				t.Fatalf("expected the suffixed ghost to stay, got %v", got)
			}
			unfail()
			r.startup()
			r.expectHandedOver(t, shortCode)
		})
	}
}

// The connector's events only start after existing rooms were handed over: the
// plain ghost couldn't bridge a message into a room it isn't in.
func TestFilteredRoomHandedOverBeforeEvents(t *testing.T) {
	t.Parallel()
	r := newFilteredRoom(t)
	r.im.Emit(imessage.MessageEvent{Message: &imessage.Text{
		MessageHeader:  imessage.MessageHeader{GUID: "code", ChatGUID: r.portal.GUID, Sender: imessage.Identifier{LocalID: filteredCode, Service: "SMS"}, Time: time.Now()},
		MessageContent: imessage.MessageContent{Body: "Your code is 1234"},
	}})
	r.br.startEvents()
	waitUntil(t, func() bool { return len(r.hs.events(room, "m.room.message")) == 1 }, "the message to be bridged")
	if sender := r.hs.events(room, "m.room.message")[0].Sender; sender != r.ghost {
		t.Errorf("expected the plain ghost to send it, got %s", sender)
	}
	r.br.background.Wait()
	r.expectHandedOver(t, shortCode)
}

// edit_ghost finds a short code's ghost by user ID, which looks the same as
// that of a phone number.
func TestEditFilteredGhostByUserID(t *testing.T) {
	t.Parallel()
	r := newFilteredRoom(t)
	r.startup()
	if got, want := r.br.GetPuppetByMXID(r.ghost), r.portal.GetDMPuppet(); got != want {
		t.Fatalf("expected the ghost of %s, got %s", want.ID, got.ID)
	}
	if got := r.br.GetPuppetByMXID(r.br.FormatPuppetMXID("+15551234567")); got.ID != "+15551234567" {
		t.Fatalf("expected a phone number to keep its plus, got %s", got.ID)
	}
}

// Name and avatar changes of the plain ghost reach suffixed rooms, and contact
// sync ignores the stored suffixed ghosts.
func TestContactSyncWithFilteredRoom(t *testing.T) {
	t.Parallel()
	r := newFilteredRoom(t)
	r.startup()
	r.im.setContact(shortCode, &imessage.Contact{FirstName: "Bank", Avatar: minimalPNG})
	r.im.setContact(filteredCode, &imessage.Contact{FirstName: "Wrong"})
	r.br.syncBlueBubblesContactProfiles()
	r.br.background.Wait()
	r.expectHandedOver(t, "Bank")
	if got := r.hs.state(room, "m.room.avatar", "")["url"]; got != r.br.GetPuppetByLocalID(shortCode).AvatarURL.String() {
		t.Errorf("expected the room to take the plain ghost's avatar, got %v", got)
	}
	if reqs := r.hs.log(on("profile"), func(req hsRequest) bool { return req.Actor == r.old }); len(reqs) != 0 {
		t.Errorf("expected the suffixed ghost's profile left alone, got %+v", reqs)
	}
}

// Deleting a room that wasn't handed over takes the suffixed ghost out too.
func TestCleanupLeavesWithFilteredGhost(t *testing.T) {
	t.Parallel()
	r := newFilteredRoom(t)
	r.portal.Cleanup(false)
	leaves := r.hs.log(on("leave"))
	if !slices.ContainsFunc(leaves, func(req hsRequest) bool { return req.Actor == r.old }) {
		t.Fatalf("expected the suffixed ghost to leave, got %+v", leaves)
	}
}

func TestFilteredShortCodeLeadingZero(t *testing.T) {
	t.Parallel()
	br, _, _ := newTestBridge(t)
	br.GetPuppetByLocalID("1234") // The unpadded code belongs to a different sender.
	ghost := br.GetPuppetByLocalID("01234(smsft)")
	if got := br.GetPuppetByMXID(ghost.MXID); got != ghost {
		t.Fatalf("lookup of %s did not return the original ghost", ghost.MXID)
	}
}

func TestConcurrentFilteredRoomCreation(t *testing.T) {
	t.Parallel()
	br, im, hs := newTestBridge(t)
	im.setContact(shortCode, &imessage.Contact{FirstName: "Bank"})
	// Register first so both rooms can start syncing the profile together.
	ghost := br.GetPuppetByLocalID(shortCode)
	if err := ghost.Intent.EnsureRegistered(); err != nil {
		t.Fatal(err)
	}
	portals := []*Portal{
		br.GetPortalByGUID("SMS;-;" + filteredCode),
		br.GetPortalByGUID("SMS;-;" + shortCode + "(smsfp)"),
	}
	start := make(chan struct{})
	done := make(chan error, len(portals))
	for _, portal := range portals {
		go func() {
			<-start
			done <- portal.CreateMatrixRoom(nil, nil)
		}()
	}
	close(start)
	for range portals {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	br.background.Wait()
	if writes := hs.count(on("profile", "displayname"), isPut); writes != 1 {
		t.Errorf("expected one shared display name update, got %d", writes)
	}
	for _, portal := range portals {
		if portal.Name != "Bank" || portal.MainIntent().UserID != ghost.MXID {
			t.Errorf("unexpected profile for %s: %q (%s)", portal.GUID, portal.Name, portal.MainIntent().UserID)
		}
	}
}

func filteredTestMessage(p *Portal, guid string, at time.Time) *imessage.Text {
	return &imessage.Text{
		MessageHeader:  imessage.MessageHeader{GUID: guid, Time: at, ChatGUID: p.GUID, Sender: p.Identifier},
		MessageContent: imessage.MessageContent{Body: guid},
	}
}

func TestFilteredRoomQueuesMessagesDuringHandover(t *testing.T) {
	t.Parallel()
	r := newFilteredRoom(t)
	r.br.Config.Bridge.Backfill.Enable = true
	seedMessage(r.br, r.portal, "old", 0, "$old")
	now := time.Now()
	a, b := filteredTestMessage(r.portal, "A", now.Add(-time.Second)), filteredTestMessage(r.portal, "B", now)
	restore := r.hs.fail(func(req hsRequest) bool { return req.Room == room && on("invite")(req) }, http.StatusForbidden, "M_FORBIDDEN")
	r.br.startEvents()
	r.im.Emit(imessage.MessageEvent{Message: a})
	waitUntil(t, func() bool { return r.hs.count(on("invite")) >= 2 }, "both invites to fail")
	r.startup()        // Startup also failed, so the loop must retry catch-up.
	r.im.setHistory(b) // Partial history must not put B ahead of A.
	other := seedPortal(t, r.br, "SMS;-;45678", "!other:example.com")
	r.im.Emit(imessage.MessageEvent{Message: b})
	r.im.Emit(imessage.MessageEvent{Message: filteredTestMessage(other, "other", now)})
	waitUntil(t, func() bool { return r.br.DB.Message.GetLastByGUID(other.GUID, "other") != nil }, "unrelated room to progress")
	if len(r.hs.events(room, "m.room.message")) != 0 {
		t.Fatal("sent messages before joining")
	}
	restore()
	waitUntil(t, func() bool { return r.br.DB.Message.GetLastByGUID(r.portal.GUID, "B") != nil }, "automatic retry without another live event")
	waitUntil(t, func() bool { return r.im.callCount("GetMessagesSinceDate") > 0 }, "deferred startup backfill")
	r.im.setHistory(a, b)
	r.startup()
	r.startup()
	events := r.hs.events(room, "m.room.message")
	if len(events) != 2 || events[0].JSON()["body"] != "A" || events[1].JSON()["body"] != "B" {
		t.Fatalf("expected A then B exactly once, got %v", events)
	}
}

func TestFilteredRoomRepublishesCreator(t *testing.T) {
	t.Parallel()
	r := newFilteredRoom(t)
	r.br.DB.KV.Set(database.KVBridgeInfoVersion, database.ExpectedBridgeInfoVersion)
	r.portal.Name = "Bank"
	r.portal.Update(nil)
	seedPuppet(r.br, shortCode, "Bank", id.ContentURI{})
	key := r.portal.getBridgeInfoStateKey()
	r.hs.setState(room, "m.bridge", key, map[string]any{"creator": string(r.old)})
	restore := r.hs.fail(func(req hsRequest) bool { return on("state", "m.bridge")(req) && isPut(req) }, http.StatusForbidden, "M_FORBIDDEN")
	r.startup()
	if r.membership(r.old) != "join" {
		t.Fatal("lost retry marker after bridge info failure")
	}
	restore()
	r.startup()
	for _, typ := range []string{"m.bridge", "uk.half-shot.bridge"} {
		if got := r.hs.state(room, typ, key)["creator"]; got != string(r.ghost) {
			t.Errorf("%s creator = %v", typ, got)
		}
	}
	writes := r.hs.count(on("state", "m.bridge"), isPut)
	r.br = restartBridge(t, r.br, r.hs, withPortalMetaAlways)
	r.startup()
	if r.membership(r.old) != "leave" || r.hs.count(on("state", "m.bridge"), isPut) != writes {
		t.Fatal("handover did not finish exactly once")
	}
}

func TestFilteredRoomAvatarHandover(t *testing.T) {
	for _, tc := range []struct{ name, route string }{
		{"absent avatar", "state"}, {"failed avatar upload", "upload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newFilteredRoom(t)
			old := id.MustParseContentURI("mxc://example.com/old")
			r.portal.AvatarURL, r.portal.AvatarHash = old, &[32]byte{1}
			r.portal.Update(nil)
			r.hs.setState(room, "m.room.avatar", "", map[string]any{"url": old.String()})
			if tc.route == "upload" {
				r.im.setContact(shortCode, &imessage.Contact{FirstName: "Bank", Avatar: minimalPNG})
			}
			restore := r.hs.fail(func(req hsRequest) bool {
				return req.Route == tc.route && (tc.route == "upload" || req.Type == "m.room.avatar" && isPut(req))
			}, http.StatusForbidden, "M_FORBIDDEN")
			r.startup()
			if r.membership(r.old) != "join" || r.hs.state(room, "m.room.avatar", "")["url"] != old.String() || r.br.DB.Portal.GetByMXID(room).AvatarURL != old {
				t.Fatal("failed sync cleared the previous avatar or lost retry marker")
			}
			restore()
			r.startup()
			stored := r.br.DB.Portal.GetByMXID(room)
			want := r.portal.GetDMPuppet().GetAvatarURL()
			if want.IsEmpty() != (tc.route == "state") || stored.AvatarURL != want || r.portal.AvatarURL != want || r.hs.state(room, "m.room.avatar", "")["url"] != want.String() || (stored.AvatarHash == nil) != want.IsEmpty() || r.membership(r.old) != "leave" {
				t.Fatalf("wrong avatar after retry: stored %v, want %v", stored.AvatarURL, want)
			}
		})
	}
}

func TestFilteredRoomDeliversDuringMetadataRetry(t *testing.T) {
	t.Parallel()
	r := newFilteredRoom(t)
	r.br.DB.KV.Set(database.KVBridgeInfoVersion, database.ExpectedBridgeInfoVersion)
	key := r.portal.getBridgeInfoStateKey()
	r.hs.setState(room, "m.bridge", key, map[string]any{"creator": string(r.old)})
	restore := r.hs.fail(func(req hsRequest) bool { return on("state", "m.bridge")(req) && isPut(req) }, http.StatusForbidden, "M_FORBIDDEN")
	r.startup()
	writes := r.hs.count(on("state", "m.bridge"), isPut)
	r.br.startEvents()
	for _, guid := range []string{"A", "B"} {
		r.im.Emit(imessage.MessageEvent{Message: filteredTestMessage(r.portal, guid, time.Now())})
	}
	waitUntil(t, func() bool {
		return r.hs.count(on("state", "m.bridge"), isPut) > writes && r.br.DB.Message.GetLastByGUID(r.portal.GUID, "B") != nil
	}, "delivery while bridge info is still failing")
	if r.membership(r.old) != "join" || r.hs.state(room, "m.bridge", key)["creator"] != string(r.old) {
		t.Fatal("expected the old ghost to stay until metadata repair")
	}
	restore()
	waitUntil(t, func() bool { return r.membership(r.old) == "leave" }, "automatic metadata repair")
	if got := r.hs.state(room, "m.bridge", key)["creator"]; got != string(r.ghost) {
		t.Fatalf("creator after retry = %v", got)
	}
	events := r.hs.events(room, "m.room.message")
	if len(events) != 2 || events[0].JSON()["body"] != "A" || events[1].JSON()["body"] != "B" {
		t.Fatalf("expected A then B exactly once, got %v", events)
	}
}

func TestFilteredRoomRetryCleansUpBeforeDelivery(t *testing.T) {
	t.Parallel()
	r := newFilteredRoom(t)
	r.br.Config.Bridge.Backfill.Enable = true
	seedMessage(r.br, r.portal, "old", 0, "$old")
	restore := r.hs.fail(on("invite"), http.StatusForbidden, "M_FORBIDDEN")
	r.startup()
	msg := filteredTestMessage(r.portal, "queued", time.Now())
	r.im.setHistory(msg)
	if ok, _ := r.portal.enqueue(imessage.MessageEvent{Message: msg}, time.Second); !ok {
		t.Fatal("failed to enqueue live message")
	}
	waitUntil(t, func() bool { return len(r.portal.Events) == 0 }, "loop to accept the queued message")
	setJoined(r.hs, room, testUser, map[string]any{"membership": "leave"})
	restore()
	waitClosed(t, r.portal.loopDone, "automatic cleanup of the empty room")
	if r.br.DB.Portal.GetByMXID(room) != nil || r.membership(r.old) != "leave" || r.membership(r.ghost) != "leave" {
		t.Fatal("expected the abandoned room to be removed and both ghosts to leave")
	}
	if len(r.hs.events(room, "m.room.message")) != 0 || r.im.callCount("GetMessagesSinceDate") != 0 {
		t.Fatal("delivered or backfilled into the abandoned room")
	}
}
