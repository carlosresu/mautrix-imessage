// mautrix-imessage - A Matrix-iMessage puppeting bridge.
// Copyright (C) 2022 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	log "maunium.net/go/maulogger/v2"

	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/bridge"
	"maunium.net/go/mautrix/bridge/bridgeconfig"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-imessage/database"
)

type User struct {
	*database.User

	bridge *IMBridge
	log    log.Logger

	DoublePuppetIntent     *appservice.IntentAPI
	doublePuppetMu         sync.RWMutex
	doublePuppetSwitchLock sync.Mutex
	dbUpdateMu             sync.Mutex
	// reloginFailedToken and reloginFailedAt record the last failed relogin for
	// tryRelogin's cooldown. Guarded by doublePuppetSwitchLock.
	reloginFailedToken string
	reloginFailedAt    time.Time

	// spaceLock serializes GetSpaceRoom so concurrent callers can't create
	// duplicate space rooms, and guards spaceMembershipChecked.
	spaceLock              sync.Mutex
	spaceMembershipChecked bool
}

var _ bridge.User = (*User)(nil)

// blockedUser is what GetIUser(..., true) returns for anyone but the bridge's
// one user, and for everyone while the bridge isn't ready or is stopping.
// Callers that assume create=true returns a non-nil bridge.User (such as
// mautrix-go's crypto allowKeyShare) never panic and cleanly reject the request
// without reading br.user or relay config.
type blockedUser id.UserID

var _ bridge.User = blockedUser("")

func (u blockedUser) GetPermissionLevel() bridgeconfig.PermissionLevel {
	return bridgeconfig.PermissionLevelBlock
}
func (u blockedUser) IsLoggedIn() bool                      { return false }
func (u blockedUser) GetManagementRoomID() id.RoomID        { return "" }
func (u blockedUser) SetManagementRoom(id.RoomID)           {}
func (u blockedUser) GetMXID() id.UserID                    { return id.UserID(u) }
func (u blockedUser) GetIDoublePuppet() bridge.DoublePuppet { return nil }
func (u blockedUser) GetIGhost() bridge.Ghost               { return nil }

func (user *User) GetPermissionLevel() bridgeconfig.PermissionLevel {
	if user == user.bridge.user {
		return bridgeconfig.PermissionLevelAdmin
	}
	return bridgeconfig.PermissionLevelBlock
}

func (user *User) IsLoggedIn() bool {
	return user == user.bridge.user
}

func (user *User) Update() {
	if user == nil || user.User == nil {
		return
	}
	user.dbUpdateMu.Lock()
	defer user.dbUpdateMu.Unlock()
	user.doublePuppetMu.RLock()
	snapshot := *user.User
	user.doublePuppetMu.RUnlock()
	snapshot.Update()
}

func (user *User) GetManagementRoomID() id.RoomID {
	user.doublePuppetMu.RLock()
	roomID := user.ManagementRoom
	user.doublePuppetMu.RUnlock()
	return roomID
}

func (user *User) SetManagementRoom(roomID id.RoomID) {
	user.doublePuppetMu.Lock()
	user.ManagementRoom = roomID
	user.doublePuppetMu.Unlock()
	user.Update()
}

func (user *User) GetMXID() id.UserID {
	return user.MXID
}

func (user *User) GetIDoublePuppet() bridge.DoublePuppet {
	if user == user.bridge.user {
		return user
	}
	return nil
}

func (user *User) GetIGhost() bridge.Ghost {
	return nil
}

func (br *IMBridge) loadDBUser() *User {
	dbUser := br.DB.User.GetByMXID(br.Config.Bridge.User)
	if dbUser == nil {
		dbUser = br.DB.User.New()
		dbUser.MXID = br.Config.Bridge.User
		dbUser.Insert()
	}
	user := br.NewUser(dbUser)
	return user
}

func (br *IMBridge) NewUser(dbUser *database.User) *User {
	user := &User{
		User:   dbUser,
		bridge: br,
		log:    br.Log.Sub("User").Sub(string(dbUser.MXID)),
	}

	return user
}

func (user *User) getDoublePuppetIntent() *appservice.IntentAPI {
	if user == nil {
		return nil
	}
	user.doublePuppetMu.RLock()
	intent := user.DoublePuppetIntent
	user.doublePuppetMu.RUnlock()
	return intent
}

func (user *User) ensureInvited(intent *appservice.IntentAPI, roomID id.RoomID, isDirect bool) (ok bool) {
	extraContent := map[string]interface{}{}
	if isDirect {
		extraContent["is_direct"] = true
	}
	if user.getDoublePuppetIntent() != nil {
		extraContent["fi.mau.will_auto_accept"] = true
	}
	_, err := intent.InviteUser(roomID, &mautrix.ReqInviteUser{UserID: user.MXID}, extraContent)
	var httpErr mautrix.HTTPError
	if err != nil && errors.As(err, &httpErr) && httpErr.RespError != nil && strings.Contains(httpErr.RespError.Err, "is already in the room") {
		user.bridge.StateStore.SetMembership(roomID, user.MXID, event.MembershipJoin)
		ok = true
		return
	} else if err != nil {
		user.log.Warnfln("Failed to invite user to %s: %v", roomID, err)
	} else {
		ok = true
	}

	if dpIntent := user.getDoublePuppetIntent(); dpIntent != nil {
		err = user.retryAsDoublePuppet(dpIntent, "joining room", func(intent *appservice.IntentAPI) error {
			return intent.EnsureJoined(roomID)
		})
		if err != nil {
			user.log.Warnfln("Failed to auto-join %s as %s: %v", roomID, user.MXID, err)
		}
	}
	return
}

func (user *User) GetSpaceRoom() id.RoomID {
	if !user.bridge.Config.Bridge.PersonalFilteringSpaces {
		return ""
	}

	user.spaceLock.Lock()
	defer user.spaceLock.Unlock()

	user.doublePuppetMu.RLock()
	spaceRoom := user.SpaceRoom
	user.doublePuppetMu.RUnlock()

	if len(spaceRoom) == 0 {
		const name = "iMessage"
		resp, err := user.bridge.Bot.CreateRoom(&mautrix.ReqCreateRoom{
			Visibility: "private",
			Name:       name,
			Topic:      fmt.Sprintf("Your %s bridged chats", name),
			InitialState: []*event.Event{{
				Type: event.StateRoomAvatar,
				Content: event.Content{
					Parsed: &event.RoomAvatarEventContent{
						URL: user.bridge.Config.AppService.Bot.ParsedAvatar,
					},
				},
			}},
			CreationContent: map[string]interface{}{
				"type": event.RoomTypeSpace,
			},
			PowerLevelOverride: &event.PowerLevelsEventContent{
				Users: map[id.UserID]int{
					user.bridge.Bot.UserID: 9001,
					user.MXID:              100,
				},
			},
			RoomVersion: "11",
		})

		if err != nil {
			user.log.Errorln("Failed to auto-create space room:", err)
		} else {
			user.doublePuppetMu.Lock()
			user.SpaceRoom = resp.RoomID
			spaceRoom = resp.RoomID
			user.doublePuppetMu.Unlock()
			user.Update()
			user.ensureInvited(user.bridge.Bot, spaceRoom, false)
		}
	} else if !user.spaceMembershipChecked && !user.bridge.StateStore.IsInRoom(spaceRoom, user.MXID) {
		user.ensureInvited(user.bridge.Bot, spaceRoom, false)
	}
	user.spaceMembershipChecked = true

	return spaceRoom
}
