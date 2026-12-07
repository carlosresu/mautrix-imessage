package bluebubbles

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"go.mau.fi/mautrix-imessage/imessage"
)

func (bb *blueBubbles) handleNewMessage(rawMessage json.RawMessage) (err error) {
	bb.log.Trace().RawJSON("rawMessage", rawMessage).Msg("handleNewMessage")

	var data Message
	err = json.Unmarshal(rawMessage, &data)
	if err != nil {
		bb.log.Warn().Err(err).RawJSON("rawMessage", rawMessage).Str("event", "handleNewMessage").Msg("Failed to parse event data")
		return err
	}

	if imessage.ItemType(data.ItemType) == imessage.ItemTypeName && len(data.Chats) > 0 &&
		bb.consumePendingGroupName(data.Chats[0].GUID, data.GroupTitle) {
		bb.log.Debug().Str("chatGUID", data.Chats[0].GUID).Str("groupTitle", data.GroupTitle).Msg("Suppressing echo of Matrix-initiated group rename")
		return nil
	}

	message, err := bb.convertBBMessageToiMessage(data)

	if err != nil {
		bb.log.Warn().Err(err).RawJSON("rawMessage", rawMessage).Str("event", "handleNewMessage").Msg("Failed to convert message data")
		return err
	}

	kind := inflightOpMessage
	var editTS int64
	if data.DateRetracted != 0 {
		kind = inflightOpRetraction
	} else if data.DateEdited != 0 {
		kind = inflightOpEdit
		editTS = data.DateEdited
	}
	if ok, err := bb.enqueueIncomingMessage(message, kind, editTS, false); !ok {
		bb.log.Warn().Err(err).Msg("Incoming message buffer is full")
	}

	if message.IsEdited || message.IsRetracted {
		return nil // the regular message channel should handle edits and unsends updates
	} else if message.IsRead {
		select {
		case bb.events <- &imessage.ReadReceipt{
			SenderGUID: message.ChatGUID,
			IsFromMe:   !message.IsFromMe,
			ChatGUID:   message.ChatGUID,
			ReadUpTo:   message.GUID,
			ReadAt:     message.ReadAt,
		}:
		default:
			bb.log.Warn().Msg("Incoming message buffer is full")
		}
	} else if message.IsDelivered {
		select {
		case bb.events <- &imessage.SendMessageStatus{
			GUID:     message.GUID,
			ChatGUID: message.ChatGUID,
			Status:   "delivered",
			Service:  imessage.ParseIdentifier(message.ChatGUID).Service,
		}:
		default:
			bb.log.Warn().Msg("Incoming message buffer is full")
		}
	}

	return nil
}

func (bb *blueBubbles) handleMessageSendError(rawMessage json.RawMessage) (err error) {
	bb.log.Trace().RawJSON("rawMessage", rawMessage).Msg("handleMessageSendError")

	var data Message
	if err = json.Unmarshal(rawMessage, &data); err != nil {
		bb.log.Warn().Err(err).RawJSON("rawMessage", rawMessage).Str("event", "handleMessageSendError").Msg("Failed to parse message send error")
		return err
	}

	if data.GUID == "" || len(data.Chats) == 0 || data.Chats[0].GUID == "" {
		return nil
	}

	chatGUID := data.Chats[0].GUID
	service := data.Handle.Service
	if service == "" {
		service = imessage.ParseIdentifier(chatGUID).Service
	}
	errMsg := "BlueBubbles failed to send message"
	if data.Error != 0 {
		errMsg = fmt.Sprintf("BlueBubbles failed to send message (error code %d)", data.Error)
	}

	select {
	case bb.events <- &imessage.SendMessageStatus{
		GUID:       data.GUID,
		ChatGUID:   chatGUID,
		Status:     "failed",
		Service:    service,
		StatusCode: strconv.Itoa(data.Error),
		Message:    errMsg,
	}:
	default:
		bb.log.Warn().Msg("Incoming message status buffer is full")
	}
	return nil
}

func (bb *blueBubbles) handleMessageUpdated(rawMessage json.RawMessage) (err error) {
	bb.log.Trace().RawJSON("rawMessage", rawMessage).Msg("handleMessageUpdated")

	var data Message
	err = json.Unmarshal(rawMessage, &data)
	if err != nil {
		bb.log.Warn().Err(err).RawJSON("rawMessage", rawMessage).Str("event", "handleMessageUpdated").Msg("Failed to parse event data")
		return err
	}

	isRetracted := data.DateRetracted != 0
	isNewEdit := false
	if data.DateEdited != 0 {
		if bb.consumePendingEdit(data.GUID, data.Text) {
			// Echo of our own Matrix-initiated edit (arrived before HTTP response or without dateEdited in response).
			bb.markEdited(data.GUID, data.DateEdited)
		} else {
			isNewEdit = bb.isNewEdit(data.GUID, data.DateEdited)
		}
	}

	// Only download attachments when forwarding a genuine new edit that may re-upload
	// a single combined attachment+caption; delivery/read/retract updates, suppressed
	// echoes, and caption-only edits do not need media fetched to disk.
	downloadAttachments := isNewEdit && !isRetracted && bb.shouldDownloadEditAttachments(countEffectiveAttachments(data.Attachments))
	message, err := bb.convertBBMessageToiMessageWithOptions(data, downloadAttachments)
	if err != nil {
		bb.log.Warn().Err(err).RawJSON("rawMessage", rawMessage).Str("event", "handleMessageUpdated").Msg("Failed to convert message data")
		return err
	}

	if isNewEdit || message.IsRetracted {
		kind := inflightOpEdit
		var editTS int64
		if message.IsRetracted {
			kind = inflightOpRetraction
		} else {
			editTS = data.DateEdited
		}
		if ok, err := bb.enqueueIncomingMessage(message, kind, editTS, false); !ok {
			bb.log.Warn().Err(err).Msg("Incoming message buffer is full")
		}
	}

	if !message.IsRetracted {
		if message.IsRead {
			select {
			case bb.events <- &imessage.ReadReceipt{
				SenderGUID: message.ChatGUID,
				IsFromMe:   !message.IsFromMe,
				ChatGUID:   message.ChatGUID,
				ReadUpTo:   message.GUID,
				ReadAt:     message.ReadAt,
			}:
			default:
				bb.log.Warn().Msg("Incoming message buffer is full")
			}
		} else if message.IsDelivered {
			select {
			case bb.events <- &imessage.SendMessageStatus{
				GUID:     message.GUID,
				ChatGUID: message.ChatGUID,
				Status:   "delivered",
				Service:  imessage.ParseIdentifier(message.ChatGUID).Service,
			}:
			default:
				bb.log.Warn().Msg("Incoming message buffer is full")
			}
		}
	}

	return nil
}

func (bb *blueBubbles) handleParticipantRemoved(rawMessage json.RawMessage) (err error) {
	bb.log.Trace().RawJSON("rawMessage", rawMessage).Msg("handleParticipantRemoved")

	return bb.chatRoomUpdate(rawMessage, "handleParticipantRemoved")
}

func (bb *blueBubbles) handleParticipantAdded(rawMessage json.RawMessage) (err error) {
	bb.log.Trace().RawJSON("rawMessage", rawMessage).Msg("handleParticipantAdded")

	return bb.chatRoomUpdate(rawMessage, "handleParticipantAdded")
}

func (bb *blueBubbles) handleParticipantLeft(rawMessage json.RawMessage) (err error) {
	bb.log.Trace().RawJSON("rawMessage", rawMessage).Msg("handleParticipantLeft")

	return bb.chatRoomUpdate(rawMessage, "handleParticipantLeft")
}

func (bb *blueBubbles) handleGroupIconChanged(rawMessage json.RawMessage) (err error) {
	bb.log.Trace().RawJSON("rawMessage", rawMessage).Msg("handleGroupIconChanged")
	// BB also fires the new message event where the icon gets updated, NOP here
	return nil
}

func (bb *blueBubbles) handleGroupIconRemoved(rawMessage json.RawMessage) (err error) {
	bb.log.Trace().RawJSON("rawMessage", rawMessage).Msg("handleGroupIconRemoved")
	// BB also fires the new message event where the icon gets removed, NOP here
	return nil
}

func (bb *blueBubbles) handleGroupNameChanged(data json.RawMessage) (err error) {
	bb.log.Trace().RawJSON("data", data).Msg("handleGroupNameChanged")
	// BB also fires the new message event where the name gets updated, NOP here
	return nil
}

func (bb *blueBubbles) chatRoomUpdate(rawMessage json.RawMessage, eventName string) (err error) {

	var data Message
	err = json.Unmarshal(rawMessage, &data)
	if err != nil {
		bb.log.Warn().Err(err).RawJSON("rawMessage", rawMessage).Str("event", eventName).Msg("Failed to parse event data")
		return err
	}

	if len(data.Chats) == 0 || data.Chats[0].GUID == "" {
		bb.log.Error().RawJSON("rawMessage", rawMessage).Str("event", eventName).Msg("Received chat update event without a chat GUID")
		return errors.New("chat update event has no chat GUID")
	}

	chat, err := bb.convertBBChatToiMessageChat(data.Chats[0])

	if err != nil {
		bb.log.Warn().Err(err).RawJSON("rawMessage", rawMessage).Str("event", eventName).Msg("Failed to convert chat data")
		return err
	}

	select {
	case bb.events <- chat:
	default:
		bb.log.Warn().Msg("Incoming chat buffer is full")
	}

	return nil
}

func (bb *blueBubbles) handleChatReadStatusChanged(data json.RawMessage) (err error) {
	bb.log.Trace().RawJSON("data", data).Msg("handleChatReadStatusChanged")

	var rec MessageReadResponse
	err = json.Unmarshal(data, &rec)
	if err != nil {
		bb.log.Warn().Err(err).Msg("Failed to parse incoming read receipt")
		return nil
	}

	if !rec.Read || rec.ChatGUID == "" {
		return nil
	}

	chatInfo, err := bb.getChatInfo(rec.ChatGUID)
	if err != nil {
		bb.log.Warn().Err(err).Str("chatID", rec.ChatGUID).Str("event", "handleChatReadStatusChanged").Msg("Failed to fetch chat info")
		return nil
	}

	if chatInfo.Data == nil || chatInfo.Data.LastMessage == nil {
		bb.log.Warn().Msg("Chat info is missing last message")
		return nil
	}

	now := time.Now()

	// chat-read-status-changed fires when the local BlueBubbles user marks a chat read/unread.
	receipt := imessage.ReadReceipt{
		SenderGUID:     rec.ChatGUID,
		IsFromMe:       true,
		ChatGUID:       rec.ChatGUID,
		ReadUpTo:       chatInfo.Data.LastMessage.GUID,
		ReadAt:         now,
		JSONUnixReadAt: timeToFloat(now),
	}

	select {
	case bb.events <- &receipt:
	default:
		bb.log.Warn().Msg("Incoming receipt buffer is full")
	}
	return nil
}

func (bb *blueBubbles) handleTypingIndicator(data json.RawMessage) (err error) {
	bb.log.Trace().RawJSON("data", data).Msg("handleTypingIndicator")

	var typingNotification TypingNotification
	err = json.Unmarshal(data, &typingNotification)
	if err != nil {
		return err
	}

	notif := imessage.TypingNotification{
		ChatGUID: typingNotification.GUID,
		Typing:   typingNotification.Display,
	}

	select {
	case bb.events <- &notif:
	default:
		bb.log.Warn().Msg("Incoming typing notification buffer is full")
	}
	return nil
}

func (bb *blueBubbles) handleIMessageAliasRemoved(data json.RawMessage) (err error) {
	bb.log.Trace().RawJSON("data", data).Msg("handleIMessageAliasRemoved")
	return ErrNotImplemented
}
