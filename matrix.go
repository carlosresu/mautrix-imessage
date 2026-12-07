package main

import (
	"encoding/json"
	"fmt"
	"time"

	"maunium.net/go/maulogger/v2"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-imessage/imessage"
)

// WebsocketCommandHandler serves the commands Beeper sends over the appservice
// websocket.
type WebsocketCommandHandler struct {
	bridge *IMBridge
	log    maulogger.Logger
}

// wsHandler adapts a typed request handler to an appservice websocket handler.
func wsHandler[Req any](fn func(cmd string, req Req) (any, error)) appservice.WebsocketHandler {
	return func(cmd appservice.WebsocketCommand) (bool, any) {
		var req Req
		if len(cmd.Data) > 0 {
			if err := json.Unmarshal(cmd.Data, &req); err != nil {
				return false, fmt.Errorf("failed to parse request: %w", err)
			}
		}
		resp, err := fn(cmd.Command, req)
		if err != nil {
			return false, err
		}
		return true, resp
	}
}

func NewWebsocketCommandHandler(br *IMBridge) *WebsocketCommandHandler {
	mx := &WebsocketCommandHandler{bridge: br, log: br.Log.Sub("MatrixWebsocket")}
	br.AS.PrepareWebsocket()
	br.AS.SetWebsocketCommandHandler("ping", wsHandler(mx.handlePing))
	br.AS.SetWebsocketCommandHandler("start_dm", wsHandler(mx.handleStartDM))
	br.AS.SetWebsocketCommandHandler("resolve_identifier", wsHandler(mx.handleStartDM))
	br.AS.SetWebsocketCommandHandler("list_contacts", wsHandler(mx.handleListContacts))
	return mx
}

func (mx *WebsocketCommandHandler) handlePing(string, struct{}) (any, error) {
	if state := mx.bridge.latestState.Load(); state != nil {
		return state, nil
	}
	return &imessage.BridgeStatus{
		StateEvent: BridgeStatusConnected,
		Timestamp:  time.Now().Unix(),
		TTL:        600,
		Source:     "bridge",
	}, nil
}

func (mx *WebsocketCommandHandler) handleStartDM(cmd string, req StartDMRequest) (any, error) {
	req.ActuallyStart = cmd == "start_dm"
	return mx.StartChat(req)
}

func (mx *WebsocketCommandHandler) handleListContacts(string, struct{}) (any, error) {
	return mx.bridge.IM.GetContactList()
}

type ProfileOverride struct {
	Displayname string `json:"displayname,omitempty"`
	PhotoURL    string `json:"photo_url,omitempty"`
}

type StartDMRequest struct {
	Identifier string `json:"identifier"`
	Force      bool   `json:"force"`
	ProfileOverride

	ActuallyStart bool `json:"-"`
}

type StartDMResponse struct {
	RoomID      id.RoomID `json:"room_id,omitempty"`
	GUID        string    `json:"guid"`
	JustCreated bool      `json:"just_created"`
}

func isNumber(number string) bool {
	for _, char := range number {
		if (char < '0' || char > '9') && char != '+' {
			return false
		}
	}
	return true
}

func (mx *WebsocketCommandHandler) StartChat(req StartDMRequest) (*StartDMResponse, error) {
	var resp StartDMResponse
	var err error

	if resp.GUID, err = mx.bridge.IM.ResolveIdentifier(req.Identifier); err != nil {
		if req.Force && req.ActuallyStart {
			mx.log.Debugfln("Failed to resolve identifier %s (%v), but forcing creation anyway", req.Identifier, err)
			resp.GUID = req.Identifier
		} else {
			return nil, fmt.Errorf("failed to resolve identifier: %w", err)
		}
	}
	parsed := imessage.ParseIdentifier(resp.GUID)
	if (parsed.Service == "SMS" || parsed.Service == "RCS") && !isNumber(parsed.LocalID) {
		return nil, fmt.Errorf("can't start %s with non-numeric identifier", parsed.Service)
	}
	// On macOS Sequoia+, an existing DM portal may be keyed under either "any;-;<localID>"
	// or a concrete service ("iMessage;-;", "RCS;-;", "SMS;-;"). Reuse an existing room in
	// either direction and persist the GUID binding so inbound messages and outbound replies
	// both use the original room and current BlueBubbles chat.
	if req.ActuallyStart && !parsed.IsGroup && parsed.LocalID != "" {
		if reused := mx.bridge.bindExistingDMPortal(resp.GUID, ""); reused != nil {
			resp.GUID = reused.GUID
			parsed = reused.Identifier
		}
	}
	if portal := mx.bridge.GetPortalByGUID(resp.GUID); len(portal.MXID) > 0 || !req.ActuallyStart {
		resp.RoomID = portal.MXID
		return &resp, nil
	} else if err = portal.CreateMatrixRoom(nil, &req.ProfileOverride); err != nil {
		return nil, fmt.Errorf("failed to create Matrix room: %w", err)
	} else {
		resp.JustCreated = true
		resp.RoomID = portal.MXID
		return &resp, nil
	}
}
