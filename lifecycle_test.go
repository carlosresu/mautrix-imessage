package main

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-imessage/imessage"
)

// reIDPortal moves the portal at oldGUID to newGUID without merging.
func reIDPortal(br *IMBridge, oldGUID, newGUID string) bool {
	portal := br.GetPortalByGUIDIfExists(oldGUID)
	return portal != nil && portal.reIDInto(newGUID, nil, true, false)
}

func incomingText(chat, guid, from, body string) *imessage.Text {
	return &imessage.Text{
		MessageHeader:  imessage.MessageHeader{GUID: guid, ChatGUID: chat, Service: "iMessage", Sender: imessage.Identifier{LocalID: from, Service: "iMessage"}, Time: time.Now()},
		MessageContent: imessage.MessageContent{Body: body},
	}
}

func loopRunning(portal *Portal) bool {
	select {
	case <-portal.loopDone:
		return false
	default:
		return true
	}
}

// After the macOS Sequoia upgrade, BlueBubbles resolves DMs to any;-; chats.
// Starting a chat must bind the existing room rather than create a new one,
// and both directions must use it after a restart.
func TestStartChatBindsExistingRoomToAnyChat(t *testing.T) {
	t.Parallel()
	const handle, anyGUID, room = "+15551234567", "any;-;+15551234567", id.RoomID("!original:example.com")
	br, im, hs := newTestBridge(t)
	im.resolve[handle] = anyGUID
	seedPortal(t, br, "iMessage;-;"+handle, room)
	resp, err := br.WebsocketHandler.StartChat(StartDMRequest{Identifier: handle, ActuallyStart: true})
	if err != nil {
		t.Fatal(err)
	}
	if resp.RoomID != room || resp.GUID != anyGUID || resp.JustCreated || hs.count(on("createRoom")) != 0 {
		t.Fatalf("expected the original room bound to %s, got %+v", anyGUID, resp)
	}

	br = restartBridge(t, br, hs)
	for _, guid := range []string{anyGUID, "iMessage;-;" + handle} {
		if got := br.GetPortalByGUID(guid).MXID; got != room {
			t.Fatalf("%s resolves to %q after restart", guid, got)
		}
	}
	br.GetPortalByGUID(anyGUID).HandleiMessage(incomingText(anyGUID, "in-1", handle, "hello after the upgrade"))
	if evts := hs.events(room, "m.room.message"); len(evts) != 1 || evts[0].JSON()["body"] != "hello after the upgrade" {
		t.Fatalf("expected the incoming message in the original room, got %d events", len(evts))
	}
	br.GetPortalByMXID(room).HandleMatrixMessage(matrixText("$out-1", room, "reply from matrix"))
	if sent := sentOf[SentText](im); len(sent) != 1 || sent[0].Chat != anyGUID || sent[0].Text != "reply from matrix" {
		t.Fatalf("expected the reply sent to %s, got %+v", anyGUID, sent)
	}
}

func TestOverlappingDMMigrationsKeepRoom(t *testing.T) {
	t.Parallel()
	const anyGUID, room = "any;-;+15559990000", id.RoomID("!keep:example.com")
	br, _, _ := newTestBridge(t)
	seedPortal(t, br, "iMessage;-;+15559990000", room)
	const workers = 8
	start := make(chan struct{})
	done := make(chan *Portal, workers)
	for range workers {
		go func() {
			<-start
			done <- br.bindExistingDMPortal(anyGUID, "iMessage")
		}()
	}
	close(start)
	for range workers {
		if p := <-done; p == nil || p.MXID != room || p.GUID != anyGUID {
			t.Fatalf("overlapping migration returned %+v", p)
		}
	}
	// Re-IDing the migrated portal to its own GUID is a no-op.
	if !br.GetPortalByGUID(anyGUID).reIDInto(anyGUID, nil, true, false) {
		t.Fatal("expected a re-ID to the same GUID to succeed")
	}
	for _, guid := range []string{anyGUID, "iMessage;-;+15559990000"} {
		if row := br.DB.Portal.GetByGUID(guid); row == nil || row.MXID != room {
			t.Fatalf("expected %s to resolve to the room in the database, got %+v", guid, row)
		}
	}
}

// Only the Sequoia any;-; migration keeps the old GUID as an alias; other
// re-IDs (such as toggling disable_sms_portals) move the portal outright.
func TestReIDAliasesOnlyForSequoiaAny(t *testing.T) {
	t.Parallel()
	cases := []struct {
		from, to string
		alias    bool
	}{
		{"iMessage;-;+15550001111", "SMS;-;+15550001111", false},
		{"iMessage;-;+15550002222", "any;-;+15550002222", true},
	}
	for _, tc := range cases {
		br, _, _ := newTestBridge(t)
		portal := seedPortal(t, br, tc.from, "")
		if !reIDPortal(br, tc.from, tc.to) {
			t.Fatalf("%s: expected the re-ID to succeed", tc.to)
		}
		br.portalsLock.Lock()
		cachedNew, cachedOld := br.portalsByGUID[tc.to], br.portalsByGUID[tc.from]
		br.portalsLock.Unlock()
		if cachedNew != portal || (cachedOld == portal) != tc.alias {
			t.Fatalf("%s: cached under new=%v old=%v", tc.to, cachedNew == portal, cachedOld == portal)
		}
		if row := br.DB.Portal.GetByGUID(tc.to); row == nil || row.GUID != tc.to {
			t.Fatalf("%s: expected the new GUID stored, got %+v", tc.to, row)
		}
		if row := br.DB.Portal.GetByGUID(tc.from); (tc.alias && (row == nil || row.GUID != tc.to)) || (!tc.alias && row != nil) {
			t.Fatalf("%s: old GUID lookup = %+v, want alias %v", tc.to, row, tc.alias)
		}
	}
}

func TestDeletedAndReplacedPortalsStopTheirLoops(t *testing.T) {
	t.Parallel()
	br, _, _ := newTestBridge(t)

	// Delete stops the loop, is idempotent, and later events don't block.
	deleted := br.GetPortalByGUID("iMessage;-;+15553000001")
	deleted.Delete()
	waitClosed(t, deleted.loopDone, "the deleted portal's loop")
	deleted.Delete()
	for range cap(deleted.MatrixMessages) + 5 {
		deleted.ReceiveMatrixEvent(nil, &event.Event{ID: "$evt"})
	}

	// Re-IDing over an empty target stops the target and keeps the source.
	source := seedPortal(t, br, "iMessage;-;+15553000002", "!src:example.com")
	emptyTarget := br.GetPortalByGUID("SMS;-;+15553000002")
	if !reIDPortal(br, source.GUID, emptyTarget.GUID) {
		t.Fatal("expected the re-ID over an empty target to succeed")
	}
	waitClosed(t, emptyTarget.loopDone, "the replaced target's loop")
	if !loopRunning(source) {
		t.Fatal("expected the re-IDed portal to keep running")
	}

	// Re-IDing a roomless portal onto an existing one deletes the old one.
	oldNoRoom := br.GetPortalByGUID("iMessage;-;+15553000003")
	existing := br.GetPortalByGUID("SMS;-;+15553000003")
	if reIDPortal(br, oldNoRoom.GUID, existing.GUID) {
		t.Fatal("expected the re-ID to report the old portal as gone")
	}
	waitClosed(t, oldNoRoom.loopDone, "the dropped portal's loop")
	if !loopRunning(existing) {
		t.Fatal("expected the existing target to keep running")
	}

	// Deleting a portal removes its secondary GUIDs from the cache.
	withAlias := br.GetPortalByGUID("any;-;+15553000004")
	withAlias.addSecondaryGUIDs([]string{"iMessage;-;+15553000004"})
	br.portalsLock.Lock()
	br.portalsByGUID["iMessage;-;+15553000004"] = withAlias
	br.portalsLock.Unlock()
	withAlias.Delete()
	waitClosed(t, withAlias.loopDone, "the aliased portal's loop")
	br.portalsLock.Lock()
	_, cached := br.portalsByGUID["iMessage;-;+15553000004"]
	br.portalsLock.Unlock()
	if cached {
		t.Fatal("expected the secondary GUID to be removed from the cache")
	}
}

// Senders racing a portal shutdown either get their message drained by the
// loop or are told the portal stopped; nothing is stranded and every temp
// file is removed.
func TestEnqueueRacingShutdownStrandsNothing(t *testing.T) {
	t.Parallel()
	br, _, _ := newTestBridge(t)
	portal := br.GetPortalByGUID("iMessage;-;+15554000001")
	resume := pausePortalLoop(t, portal)
	const senders = 40
	paths := make([]string, senders)
	for i := range paths {
		paths[i] = writeTemp(t, fmt.Sprintf("att-%d.bin", i), []byte("x"))
	}
	var accepted, rejected atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range senders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			msg := &imessage.Text{
				MessageHeader:  imessage.MessageHeader{GUID: fmt.Sprintf("msg-%d", i), ChatGUID: portal.GUID},
				MessageContent: imessage.MessageContent{Attachments: []imessage.Attachment{&imessage.LocalFile{Path: paths[i]}}},
			}
			if ok, stopped := portal.enqueue(imessage.MessageEvent{Message: msg}, time.Second); ok {
				accepted.Add(1)
			} else {
				if !stopped {
					t.Errorf("msg-%d rejected without the portal stopping", i)
				}
				rejected.Add(1)
				imessage.RemoveTempFiles(msg)
			}
		}()
	}
	close(start)
	portal.stopLoop()
	resume()
	waitClosed(t, portal.loopDone, "the portal loop")
	wg.Wait()

	late := &imessage.Text{
		MessageHeader:  imessage.MessageHeader{GUID: "late", ChatGUID: portal.GUID},
		MessageContent: imessage.MessageContent{Attachments: []imessage.Attachment{&imessage.LocalFile{Path: writeTemp(t, "late.bin", []byte("x"))}}},
	}
	if ok, stopped := portal.enqueue(imessage.MessageEvent{Message: late}, time.Second); ok || !stopped {
		t.Fatalf("late enqueue = (%v, %v), want (false, true)", ok, stopped)
	}
	if n := len(portal.Events); n != 0 || accepted.Load()+rejected.Load() != senders {
		t.Fatalf("%d events stranded; %d accepted + %d rejected of %d", n, accepted.Load(), rejected.Load(), senders)
	}
	for i, p := range paths {
		if !fileGone(p) {
			t.Fatalf("temp attachment %d leaked", i)
		}
	}
}

// An edit discarded by the shutdown drain must not be recorded as bridged,
// so BlueBubbles re-emits it on the next catch-up.
func TestDrainedEditIsNotRecordedAsBridged(t *testing.T) {
	t.Parallel()
	br, _, _ := newTestBridge(t)
	// A bridged message, so a drain that wrongly handled the edit would
	// record it.
	portal := seedPortal(t, br, "iMessage;-;+15554000002", room)
	seedMessage(br, portal, "edit-drain-1", 0, "$edit-drain-1")
	resume := pausePortalLoop(t, portal)
	base := time.Now().Add(-time.Minute)
	edit := &imessage.Edit{
		MessageHeader:  imessage.MessageHeader{GUID: "edit-drain-1", ChatGUID: portal.GUID, IsFromMe: true, Time: base},
		MessageContent: imessage.MessageContent{Body: "edited text"},
		EditedAt:       base.Add(5 * time.Second).UnixMilli(),
	}
	if ok, _ := portal.enqueue(imessage.MessageEvent{Message: edit}, time.Second); !ok {
		t.Fatal("failed to enqueue the edit")
	}
	portal.stopLoop()
	resume()
	waitClosed(t, portal.loopDone, "the portal loop")
	if got := portal.lastBridgedEdit(edit.GUID); got != 0 {
		t.Fatalf("expected the drained edit not to be recorded, got %d", got)
	}
}

func TestReIDDatabaseFailureKeepsPortals(t *testing.T) {
	t.Parallel()
	br, _, _ := newTestBridge(t)
	portal := br.GetPortalByGUID("iMessage;-;+15555000001")
	srcPortal := seedPortal(t, br, "iMessage;-;+15555000002", "!src:example.com")
	emptyTarget := br.GetPortalByGUID("SMS;-;+15555000002")
	if _, err := br.DB.Exec(`CREATE TRIGGER block_portal_reid BEFORE UPDATE OF guid ON portal BEGIN SELECT RAISE(ABORT, 'simulated failure'); END`); err != nil {
		t.Fatal(err)
	}

	if reIDPortal(br, portal.GUID, "SMS;-;+15555000001") {
		t.Fatal("expected the re-ID to fail")
	}
	br.portalsLock.Lock()
	cachedOld, cachedNew := br.portalsByGUID["iMessage;-;+15555000001"], br.portalsByGUID["SMS;-;+15555000001"]
	br.portalsLock.Unlock()
	if portal.GUID != "iMessage;-;+15555000001" || cachedOld != portal || cachedNew != nil {
		t.Fatalf("expected the portal unchanged and cached under its old GUID, got %q", portal.GUID)
	}
	if row := br.DB.Portal.GetByGUID(portal.GUID); row == nil || row.GUID != portal.GUID {
		t.Fatalf("expected the portal still stored, got %+v", row)
	}

	// Replacing an empty target rolls back too.
	if reIDPortal(br, srcPortal.GUID, emptyTarget.GUID) {
		t.Fatal("expected the re-ID over an empty target to fail")
	}
	if br.DB.Portal.GetByGUID(emptyTarget.GUID) == nil || !loopRunning(emptyTarget) {
		t.Fatal("expected the empty target to survive the rollback")
	}
}

// Messages queued on a portal that is merged away or dropped by a re-ID are
// forwarded to the surviving room.
func TestRetiredPortalForwardsQueuedMessages(t *testing.T) {
	t.Parallel()
	const survivorRoom, retiredRoom = id.RoomID("!survivor:example.com"), id.RoomID("!retired:example.com")
	for _, how := range []string{"merge", "re-ID"} {
		t.Run(how, func(t *testing.T) {
			br, _, hs := newTestBridge(t)
			survivor := seedPortal(t, br, "iMessage;-;+15556000001", survivorRoom)
			retired := seedPortal(t, br, "iMessage;-;alice@example.com", retiredRoom)
			resume := pausePortalLoop(t, retired)
			if ok, _ := retired.enqueue(imessage.MessageEvent{Message: incomingText(retired.GUID, "queued-1", "+15556000001", "arrived meanwhile")}, time.Second); !ok {
				t.Fatal("failed to queue the message")
			}
			if how == "merge" {
				survivor.Merge([]*Portal{retired})
			} else if reIDPortal(br, retired.GUID, survivor.GUID) {
				t.Fatal("expected the re-ID to drop the old portal")
			}
			resume()
			waitClosed(t, retired.loopDone, "the retired portal's loop")
			if how == "merge" {
				if br.GetPortalByMXID(survivorRoom) != survivor || br.GetPortalByMXID(retiredRoom) != nil || br.GetPortalByGUID(retired.GUID) != survivor {
					t.Fatal("expected the retired room and GUID to resolve to the survivor only")
				}
			}
			waitUntil(t, func() bool { return len(hs.events(survivorRoom, "m.room.message")) == 1 }, "the queued message in the survivor room")
			if n := len(hs.events(retiredRoom, "m.room.message")); n != 0 {
				t.Fatalf("expected nothing sent to the retired room, got %d", n)
			}
		})
	}
}
