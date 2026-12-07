package main

import (
	"errors"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridge/status"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-imessage/config"
	"go.mau.fi/mautrix-imessage/imessage"
)

var withStatusEvents = withBridge(func(cfg *config.BridgeConfig) { cfg.MessageStatusEvents = true })

// statusRooms returns the rooms that got a message status for evtID.
func statusRooms(hs *fakeHS, evtID id.EventID) []id.RoomID {
	var rooms []id.RoomID
	for _, req := range hs.log(on("send", "com.beeper.message_send_status"), succeeded) {
		if rel, _ := req.JSON()["m.relates_to"].(map[string]any); rel["event_id"] == string(evtID) {
			rooms = append(rooms, req.Room)
		}
	}
	return rooms
}

// redirect queues evt on retired while its loop is paused, redirects retired
// into survivor, and waits for survivor to finish sending it.
func redirect(t *testing.T, im *fakeIM, retired, survivor *Portal, evt *event.Event) {
	t.Helper()
	sent := len(im.Sent())
	resume := pausePortalLoop(t, retired)
	if evt != nil {
		retired.ReceiveMatrixEvent(nil, evt)
	}
	retired.stopLoopInto(survivor)
	resume()
	waitClosed(t, retired.loopDone, "the retired portal's loop")
	if evt != nil {
		im.waitSent(t, sent+1)
		flushPortalLoop(t, survivor)
	}
}

// Matrix messages queued on a portal that stops are sent by the portal that
// replaces it, or failed with a status if there is none.
func TestQueuedMatrixMessagesFollowRedirect(t *testing.T) {
	t.Parallel()
	br, im, hs := newTestBridge(t, withStatusEvents)
	retired := seedPortal(t, br, "SMS;-;+15557000001", "!retired:example.com")
	survivor := seedPortal(t, br, "iMessage;-;+15557000001", "!survivor:example.com")
	redirect(t, im, retired, survivor, matrixText("$out-1", retired.MXID, "hello across merge"))
	if sent := sentOf[SentText](im); len(sent) != 1 || sent[0].Chat != survivor.GUID || sent[0].Text != "hello across merge" {
		t.Fatalf("expected one send to %s, got %+v", survivor.GUID, sent)
	}

	deleted := seedPortal(t, br, "any;-;+15557000001", "!deleted:example.com")
	resume := pausePortalLoop(t, deleted)
	deleted.ReceiveMatrixEvent(nil, matrixText("$orphan", deleted.MXID, "no target"))
	deleted.stopLoop()
	resume()
	waitClosed(t, deleted.loopDone, "the deleted portal's loop")
	deleted.ReceiveMatrixEvent(nil, matrixText("$post-stop", deleted.MXID, "after stop"))
	for _, evtID := range []id.EventID{"$orphan", "$post-stop"} {
		if rooms := statusRooms(hs, evtID); len(rooms) != 1 || rooms[0] != deleted.MXID {
			t.Errorf("expected a failure status for %s, got %v", evtID, rooms)
		}
	}
	if n := len(im.Sent()); n != 1 {
		t.Fatalf("expected nothing more sent, got %d sends", n)
	}
}

// When both portals share a room (Beeper merges rooms), the redirected
// message is mapped and acknowledged normally.
func TestRedirectedMessageInMergedRoom(t *testing.T) {
	t.Parallel()
	const merged = id.RoomID("!merged:example.com")
	br, im, hs := newTestBridge(t, withStatusEvents)
	retired := br.GetPortalByGUID("SMS;-;+15557100001")
	retired.MXID = merged
	survivor := seedPortal(t, br, "iMessage;-;+15557100001", merged)
	evt := matrixText("$merged-out", merged, "hello merged")
	redirect(t, im, retired, survivor, evt)
	if row := br.DB.Message.GetByGUID(survivor.GUID, "sent-1", 0); row == nil || row.MXID != evt.ID {
		t.Fatalf("expected sent-1 mapped to %s, got %+v", evt.ID, row)
	}
	if rooms := statusRooms(hs, evt.ID); len(rooms) != 1 || rooms[0] != merged {
		t.Fatalf("expected a status in the merged room, got %v", rooms)
	}
}

// When the rooms differ, the survivor must not map or reference the other
// room's event, and the iMessage echo is bridged as a new message.
func TestRedirectedMessageFromAnotherRoom(t *testing.T) {
	t.Parallel()
	const retiredRoom, survivorRoom = id.RoomID("!retired:example.com"), id.RoomID("!survivor:example.com")
	br, im, hs := newTestBridge(t, withStatusEvents)
	loginDoublePuppet(t, br, hs, "dp-token")
	retired := seedPortal(t, br, "SMS;-;+15557100002", retiredRoom)
	survivor := seedPortal(t, br, "iMessage;-;+15557100002", survivorRoom)
	evt := matrixText("$cross-out", retiredRoom, "hello across rooms")
	redirect(t, im, retired, survivor, evt)
	if sent := sentOf[SentText](im); len(sent) != 1 || sent[0].Chat != survivor.GUID {
		t.Fatalf("expected one send to %s, got %+v", survivor.GUID, sent)
	}
	if br.DB.Message.GetByGUID(survivor.GUID, "sent-1", 0) != nil || br.DB.Message.GetByMXID(evt.ID) != nil {
		t.Fatal("expected the foreign event not to be mapped")
	}
	survivor.sendErrorMessage(evt, errors.New("boom"), "boom", true, status.MsgStatusPermFailure)
	foreign := &event.Event{ID: "$cross-reaction", RoomID: retiredRoom, Sender: testUser, Type: event.EventReaction}
	survivor.sendUnsupportedCheckpoint(foreign, status.MsgStepRemote, errors.New("unsupported"))
	local := &event.Event{ID: "$local-reaction", RoomID: survivorRoom, Sender: testUser, Type: event.EventReaction}
	survivor.sendUnsupportedCheckpoint(local, status.MsgStepRemote, errors.New("unsupported"))
	if len(statusRooms(hs, evt.ID)) != 0 || len(statusRooms(hs, foreign.ID)) != 0 {
		t.Fatal("expected no status referencing events in another room")
	}
	if rooms := statusRooms(hs, local.ID); len(rooms) != 1 || rooms[0] != survivorRoom {
		t.Fatalf("expected a status for the same-room event, got %v", rooms)
	}

	survivor.HandleiMessage(&imessage.Text{
		MessageHeader:  imessage.MessageHeader{GUID: "sent-1", ChatGUID: survivor.GUID, IsFromMe: true, Service: "iMessage", Time: time.Now()},
		MessageContent: imessage.MessageContent{Body: "hello across rooms"},
	})
	if n := len(hs.events(survivorRoom, "m.room.message")); n != 1 {
		t.Fatalf("expected the echo bridged into the survivor room, got %d messages", n)
	}
	if row := br.DB.Message.GetByGUID(survivor.GUID, "sent-1", 0); row == nil || row.MXID == "" || row.MXID == evt.ID {
		t.Fatalf("expected the echo mapped to a new event, got %+v", row)
	}
}

func TestMatrixMetaOnStoppedPortalIsRedirected(t *testing.T) {
	t.Parallel()
	br, im, _ := newTestBridge(t)
	retired := seedPortal(t, br, "iMessage;+;chat-old", "!old:example.com")
	survivor := seedPortal(t, br, "iMessage;+;chat-new", "!new:example.com")
	redirect(t, im, retired, survivor, nil)
	retired.HandleMatrixMeta(br.user, &event.Event{
		ID: "$rename", RoomID: retired.MXID, Sender: testUser, Type: event.StateRoomName,
		Content: event.Content{Parsed: &event.RoomNameEventContent{Name: "Renamed group"}},
	})
	sent := im.waitSent(t, 1)
	if change, ok := sent[0].(SentGroupChange); !ok || change.Chat != survivor.GUID || change.Action != "name" || change.Value != "Renamed group" {
		t.Fatalf("expected the rename sent to %s, got %+v", survivor.GUID, sent)
	}
	flushPortalLoop(t, survivor)
}
