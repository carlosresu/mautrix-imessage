package bluebubbles

import (
	"errors"
	"fmt"
	"strings"

	"go.mau.fi/mautrix-imessage/imessage"
)

func (bb *blueBubbles) getChatInfo(chatID string) (*ChatResponse, error) {
	bb.log.Trace().Str("chatID", chatID).Msg("getChatInfo")

	var chatResponse ChatResponse

	// DEVNOTE: it doesn't appear we should URL Encode the chatID... 😬
	//          the BlueBubbles API returned 404s, sometimes, with URL encoding
	err := bb.apiGet(fmt.Sprintf("/api/v1/chat/%s", chatID), map[string]string{
		"with": "participants,lastMessage",
	}, &chatResponse)
	if err != nil {
		return nil, err
	}

	if chatResponse.Data == nil {
		return nil, errors.New("chat is missing data payload")
	}

	return &chatResponse, nil
}

func (bb *blueBubbles) GetChatInfo(chatID string) (*imessage.ChatInfo, error) {
	bb.log.Trace().Str("chatID", chatID).Msg("GetChatInfo")

	chatResponse, err := bb.getChatInfo(chatID)
	if err != nil {
		bb.log.Error().Err(err).Str("chatID", chatID).Msg("Failed to fetch chat info")
		return nil, err
	}

	chatInfo, err := bb.convertBBChatToiMessageChat(*chatResponse.Data)
	if err != nil {
		bb.log.Error().Err(err).Str("chatID", chatID).Msg("Failed to convert chat info")
		return nil, err
	}

	return chatInfo, nil
}

func (bb *blueBubbles) GetGroupAvatar(chatID string) (*imessage.Attachment, error) {
	bb.log.Trace().Str("chatID", chatID).Msg("GetGroupAvatar")

	chatResponse, err := bb.getChatInfo(chatID)
	if err != nil {
		bb.log.Error().Err(err).Str("chatID", chatID).Msg("Failed to fetch chat info")
		return nil, err
	}

	if len(chatResponse.Data.Properties) < 1 {
		return nil, nil
	}

	properties := chatResponse.Data.Properties[0]

	if properties.GroupPhotoGUID == nil {
		return nil, nil
	}

	attachment, err := bb.downloadAttachment(*properties.GroupPhotoGUID)
	if err != nil {
		bb.log.Error().Err(err).Str("chatID", chatID).Msg("Failed to download group avatar")
		return nil, err
	}

	return attachment, nil
}

func isCarrierGroupService(service string) bool {
	return strings.EqualFold(service, "SMS") || strings.EqualFold(service, "RCS")
}

func (bb *blueBubbles) CreateGroup(users []string, initialMessage string) (*imessage.CreateGroupResponse, error) {
	bb.log.Trace().Interface("users", users).Msg("CreateGroup")

	if !bb.usingPrivateAPI.Load() {
		bb.log.Warn().Interface("users", users).Msg("The private-api isn't enabled in BlueBubbles, can't create group")
		return nil, errors.ErrUnsupported
	}
	if len(users) == 0 {
		return nil, errors.New("at least one participant is required to create a group")
	}
	trimmedMsg := strings.TrimSpace(initialMessage)
	if trimmedMsg == "" {
		return nil, errors.New("initial message is required to create a group chat in BlueBubbles")
	}

	service := "iMessage"
	addresses := make([]string, 0, len(users))
	for _, user := range users {
		var addr string
		var explicitService string
		if strings.Contains(user, ";") {
			parsed := imessage.ParseIdentifier(user)
			explicitService = parsed.Service
			addr = parsed.LocalID
		} else {
			addr = strings.TrimSpace(user)
		}
		if addr == "" {
			continue
		}
		addresses = append(addresses, addr)

		// BlueBubbles /api/v1/chat/new supports "iMessage" and "SMS" (the carrier
		// service). Route known RCS recipients through "SMS" rather than leaving
		// the default "iMessage" service.
		if service != "SMS" {
			if isCarrierGroupService(explicitService) {
				service = "SMS"
			} else if explicitService == "" || explicitService == "any" {
				resolvedSvc := bb.getResolvedHandleService(addr)
				if resolvedSvc == "" {
					resolvedSvc = bb.lookupHandleService(addr)
				}
				if isCarrierGroupService(resolvedSvc) {
					service = "SMS"
				}
			}
		}
	}
	if len(addresses) == 0 {
		return nil, errors.New("no valid participant addresses provided")
	}

	req := CreateChatRequest{
		Addresses: addresses,
		Service:   service,
		Method:    "private-api",
		Message:   trimmedMsg,
		TempGUID:  fmt.Sprintf("temp-%s", RandString(8)),
	}

	var res CreateChatResponse
	if err := bb.apiSendPost("/api/v1/chat/new", req, &res); err != nil {
		bb.log.Error().Err(err).Any("response", res).Msg("Failure when creating group chat in BlueBubbles")
		return nil, err
	}
	if res.Status != 200 || res.Data.GUID == "" {
		bb.log.Error().Int64("statusCode", res.Status).Any("response", res).Msg("Failure when creating group chat in BlueBubbles")
		return nil, fmt.Errorf("could not create group chat (status %d: %s)", res.Status, res.Message)
	}

	return &imessage.CreateGroupResponse{
		GUID:     res.Data.GUID,
		ThreadID: res.Data.GroupID,
	}, nil
}

func (bb *blueBubbles) requireGroupAdmin(chatID string) error {
	if !bb.usingPrivateAPI.Load() {
		return errors.ErrUnsupported
	}
	parsed := imessage.ParseIdentifier(chatID)
	if !parsed.IsGroup {
		return errors.New("chat is not a group chat")
	}
	if parsed.Service == "SMS" || (parsed.Service == "any" && bb.getChatService(chatID) == "SMS") {
		return errors.New("SMS/MMS group chats cannot be modified")
	}
	return nil
}

func normalizeParticipantAddress(address string) string {
	trimmed := strings.TrimSpace(address)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, ";") {
		if parsed := imessage.ParseIdentifier(trimmed); parsed.LocalID != "" {
			trimmed = parsed.LocalID
		}
	}
	if !strings.Contains(trimmed, "@") {
		if digits := numericOnly(trimmed); digits != "" {
			return "+" + digits
		}
	}
	return trimmed
}

func (bb *blueBubbles) SetGroupName(chatID, name string) error {
	bb.log.Trace().Str("chatID", chatID).Str("name", name).Msg("SetGroupName")
	if err := bb.requireGroupAdmin(chatID); err != nil {
		return err
	}

	bb.setPendingGroupName(chatID, name)
	var res GenericResponse
	if err := bb.apiPut(fmt.Sprintf("/api/v1/chat/%s", chatID), UpdateChatRequest{DisplayName: name}, &res); err != nil {
		bb.clearPendingGroupName(chatID, name)
		return err
	}
	if res.Status != 0 && res.Status != 200 {
		bb.clearPendingGroupName(chatID, name)
		return fmt.Errorf("could not rename group chat (status %d: %s)", res.Status, res.Message)
	}
	return nil
}

func (bb *blueBubbles) AddGroupParticipant(chatID, address string) error {
	bb.log.Trace().Str("chatID", chatID).Str("address", address).Msg("AddGroupParticipant")
	if err := bb.requireGroupAdmin(chatID); err != nil {
		return err
	}
	normalized := normalizeParticipantAddress(address)
	if normalized == "" {
		return errors.New("participant address is empty")
	}
	var res GenericResponse
	if err := bb.apiPost(fmt.Sprintf("/api/v1/chat/%s/participant/add", chatID), ChatParticipantRequest{Address: normalized}, &res); err != nil {
		return err
	}
	if res.Status != 0 && res.Status != 200 {
		return fmt.Errorf("could not add participant %s (status %d: %s)", normalized, res.Status, res.Message)
	}
	return nil
}

func (bb *blueBubbles) RemoveGroupParticipant(chatID, address string) error {
	bb.log.Trace().Str("chatID", chatID).Str("address", address).Msg("RemoveGroupParticipant")
	if err := bb.requireGroupAdmin(chatID); err != nil {
		return err
	}
	normalized := normalizeParticipantAddress(address)
	if normalized == "" {
		return errors.New("participant address is empty")
	}
	var res GenericResponse
	if err := bb.apiPost(fmt.Sprintf("/api/v1/chat/%s/participant/remove", chatID), ChatParticipantRequest{Address: normalized}, &res); err != nil {
		return err
	}
	if res.Status != 0 && res.Status != 200 {
		return fmt.Errorf("could not remove participant %s (status %d: %s)", normalized, res.Status, res.Message)
	}
	return nil
}

func (bb *blueBubbles) SetGroupAvatar(chatID, filename string, data []byte) error {
	bb.log.Trace().Str("chatID", chatID).Str("filename", filename).Int("size", len(data)).Msg("SetGroupAvatar")
	if err := bb.requireGroupAdmin(chatID); err != nil {
		return err
	}
	if len(data) == 0 {
		return errors.New("avatar data is empty")
	}
	if filename == "" {
		filename = "avatar.jpg"
	}
	var res GenericResponse
	if err := bb.apiPostAsFormData(fmt.Sprintf("/api/v1/chat/%s/icon", chatID), map[string]interface{}{
		"icon": formFile{Filename: filename, Data: data},
	}, &res); err != nil {
		return err
	}
	if res.Status != 0 && res.Status != 200 {
		return fmt.Errorf("could not set group avatar (status %d: %s)", res.Status, res.Message)
	}
	return nil
}

func (bb *blueBubbles) RemoveGroupAvatar(chatID string) error {
	bb.log.Trace().Str("chatID", chatID).Msg("RemoveGroupAvatar")
	if err := bb.requireGroupAdmin(chatID); err != nil {
		return err
	}
	var res GenericResponse
	if err := bb.apiDelete(fmt.Sprintf("/api/v1/chat/%s/icon", chatID), nil, &res); err != nil {
		return err
	}
	if res.Status != 0 && res.Status != 200 {
		return fmt.Errorf("could not remove group avatar (status %d: %s)", res.Status, res.Message)
	}
	return nil
}

func (bb *blueBubbles) LeaveGroup(chatID string) error {
	bb.log.Trace().Str("chatID", chatID).Msg("LeaveGroup")
	if err := bb.requireGroupAdmin(chatID); err != nil {
		return err
	}
	var res GenericResponse
	if err := bb.apiPost(fmt.Sprintf("/api/v1/chat/%s/leave", chatID), nil, &res); err != nil {
		return err
	}
	if res.Status != 0 && res.Status != 200 {
		return fmt.Errorf("could not leave group chat (status %d: %s)", res.Status, res.Message)
	}
	return nil
}
