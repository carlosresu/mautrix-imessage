package main

import (
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridge/bridgeconfig"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func (portal *Portal) Merge(others []*Portal) {
	roomIDs := make([]id.RoomID, 0, len(others))
	guids := make([]string, 0, len(others))
	alreadyAdded := map[string]struct{}{}
	for _, other := range others {
		if other == portal {
			continue
		}
		if _, ok := alreadyAdded[other.GUID]; ok {
			continue
		}
		if other.MXID != "" {
			roomIDs = append(roomIDs, other.MXID)
		}
		guids = append(guids, other.GUID)
		alreadyAdded[other.GUID] = struct{}{}
		for _, secondaryGUID := range other.SecondaryGUIDs {
			if _, ok := alreadyAdded[secondaryGUID]; !ok {
				alreadyAdded[secondaryGUID] = struct{}{}
				guids = append(guids, secondaryGUID)
			}
		}
	}
	if portal.MXID != "" {
		roomIDs = append(roomIDs, portal.MXID)
	}
	var newRoomID id.RoomID
	var req *mautrix.ReqBeeperMergeRoom
	portal.log.Debugfln("Merging room with %v (%v)", guids, roomIDs)
	if len(roomIDs) > 1 && portal.bridge.Config.Homeserver.Software == bridgeconfig.SoftwareHungry {
		newRoom, _ := portal.getRoomCreateContent()
		req = &mautrix.ReqBeeperMergeRoom{
			NewRoom: *newRoom,
			Key:     bridgeInfoHandle,
			Rooms:   roomIDs,
			User:    portal.MainIntent().UserID,
		}
		resp, err := portal.MainIntent().BeeperMergeRooms(req)
		if err != nil {
			portal.log.Errorfln("Failed to merge room: %v", err)
			return
		}
		portal.log.Debugfln("Got merged room ID %s", resp.RoomID)
		newRoomID = resp.RoomID
	} else if len(roomIDs) > 1 {
		portal.log.Debugfln("Deleting old rooms as homeserver doesn't support merging")
		for _, other := range others {
			other.Cleanup(false)
		}
	} else if len(roomIDs) == 1 && portal.MXID == "" {
		portal.log.Debugfln("Using old room ID as new one")
		newRoomID = roomIDs[0]
	}
	portal.bridge.portalsLock.Lock()
	defer portal.bridge.portalsLock.Unlock()

	txn, err := portal.bridge.DB.Begin()
	if err != nil {
		portal.log.Errorln("Failed to begin transaction to merge rooms:", err)
		return
	}
	portal.log.Debugln("Updating portal GUIDs in message table")
	portal.bridge.DB.Message.MergePortalGUID(txn, portal.GUID, guids...)
	portal.log.Debugln("Updating merged chat table")
	portal.bridge.DB.MergedChat.Set(txn, portal.GUID, guids...)
	for _, guid := range guids {
		portal.bridge.portalsByGUID[guid] = portal
	}
	portal.addSecondaryGUIDs(guids)
	if newRoomID != "" {
		portal.log.Debugln("Updating in-memory caches")
		for _, roomID := range roomIDs {
			delete(portal.bridge.portalsByMXID, roomID)
		}
		portal.bridge.portalsByMXID[newRoomID] = portal
		portal.MXID = newRoomID
		portal.InSpace = false
		portal.FirstEventID = ""
		portal.Update(txn)
	}
	err = txn.Commit()
	if err != nil {
		portal.log.Errorln("Failed to commit room merge transaction:", err)
	} else {
		for _, other := range others {
			if other != nil && other != portal {
				if len(other.MXID) > 0 && portal.bridge.portalsByMXID[other.MXID] == other {
					delete(portal.bridge.portalsByMXID, other.MXID)
				}
				other.stopLoopInto(portal)
			}
		}
		portal.log.Infofln("Finished merging %v -> %s / %v -> %s", guids, portal.GUID, roomIDs, newRoomID)
		if newRoomID != "" {
			portal.addToSpace(portal.bridge.user)
			portal.bridge.user.UpdateDirectChats(map[id.UserID][]id.RoomID{portal.GetDMPuppet().MXID: {portal.MXID}})
			if req != nil {
				for _, user := range req.NewRoom.Invite {
					portal.bridge.StateStore.SetMembership(portal.MXID, user, event.MembershipJoin)
				}
			}
		}
	}
}
