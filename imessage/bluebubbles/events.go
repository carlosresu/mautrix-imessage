package bluebubbles

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"go.mau.fi/mautrix-imessage/imessage"
)

// BlueBubbles Socket.IO event names.
// Ref: https://github.com/BlueBubblesApp/bluebubbles-server/blob/master/packages/server/src/server/events.ts
const (
	NewMessage            = "new-message"
	MessageSendError      = "message-send-error"
	MessageUpdated        = "updated-message"
	ParticipantRemoved    = "participant-removed"
	ParticipantAdded      = "participant-added"
	ParticipantLeft       = "participant-left"
	GroupIconChanged      = "group-icon-changed"
	GroupIconRemoved      = "group-icon-removed"
	ChatReadStatusChanged = "chat-read-status-changed"
	TypingIndicator       = "typing-indicator"
	GroupNameChanged      = "group-name-change"
	IMessageAliasRemoved  = "imessage-alias-removed"
)

// wireEvent is a BlueBubbles Socket.IO event, decoded once from its payload.
//
//sumtype:decl
type wireEvent interface{ isWireEvent() }

type (
	// wireNewMessage is a new message, including group changes, which
	// BlueBubbles sends as messages with an item type.
	wireNewMessage struct{ msg Message }
	// wireUpdatedMessage is a delivery, read, edit or unsend of a message.
	wireUpdatedMessage struct{ msg Message }
	// wireSendError reports that a message the bridge sent failed.
	wireSendError struct{ msg Message }
	// wireChatChanged is a participant change in the message's chat.
	wireChatChanged struct{ msg Message }
	// wireReadStatus is the Mac's user marking a chat read or unread.
	wireReadStatus struct{ status MessageReadResponse }
	// wireTyping is a typing indicator.
	wireTyping struct{ typing TypingNotification }
	// wireIgnored is an event the bridge doesn't act on: group name and icon
	// changes also arrive as new messages, and alias removal isn't bridged.
	wireIgnored struct{ name string }
)

func (wireNewMessage) isWireEvent()     {}
func (wireUpdatedMessage) isWireEvent() {}
func (wireSendError) isWireEvent()      {}
func (wireChatChanged) isWireEvent()    {}
func (wireReadStatus) isWireEvent()     {}
func (wireTyping) isWireEvent()         {}
func (wireIgnored) isWireEvent()        {}

var errUnknownEvent = errors.New("unknown BlueBubbles event")

func decodeWireEvent(name string, payload json.RawMessage) (wireEvent, error) {
	var msg Message
	switch name {
	case NewMessage, MessageUpdated, MessageSendError, ParticipantRemoved, ParticipantAdded, ParticipantLeft:
		if err := json.Unmarshal(payload, &msg); err != nil {
			return nil, err
		}
	}
	switch name {
	case NewMessage:
		return wireNewMessage{msg}, nil
	case MessageUpdated:
		return wireUpdatedMessage{msg}, nil
	case MessageSendError:
		return wireSendError{msg}, nil
	case ParticipantRemoved, ParticipantAdded, ParticipantLeft:
		return wireChatChanged{msg}, nil
	case ChatReadStatusChanged:
		var status MessageReadResponse
		if err := json.Unmarshal(payload, &status); err != nil {
			return nil, err
		}
		return wireReadStatus{status}, nil
	case TypingIndicator:
		var typing TypingNotification
		if err := json.Unmarshal(payload, &typing); err != nil {
			return nil, err
		}
		return wireTyping{typing}, nil
	case GroupIconChanged, GroupIconRemoved, GroupNameChanged, IMessageAliasRemoved:
		return wireIgnored{name}, nil
	}
	return nil, fmt.Errorf("%w %q", errUnknownEvent, name)
}

// handleEvent decodes and handles one Socket.IO event.
func (bb *blueBubbles) handleEvent(name string, payload json.RawMessage) error {
	bb.log.Trace().Str("event", name).RawJSON("payload", payload).Msg("Received BlueBubbles event")
	evt, err := decodeWireEvent(name, payload)
	if err != nil {
		return fmt.Errorf("failed to decode %s event: %w", name, err)
	}
	switch evt := evt.(type) {
	case wireNewMessage:
		return bb.handleNewMessage(evt.msg)
	case wireUpdatedMessage:
		return bb.handleMessageUpdated(evt.msg)
	case wireSendError:
		bb.handleMessageSendError(evt.msg)
	case wireChatChanged:
		return bb.handleChatChanged(evt.msg)
	case wireReadStatus:
		bb.handleChatReadStatusChanged(evt.status)
	case wireTyping:
		bb.emit(&imessage.TypingNotification{ChatGUID: evt.typing.GUID, Typing: evt.typing.Display})
	case wireIgnored:
	}
	return nil
}

// emit hands evt to the bridge without blocking the websocket reader.
func (bb *blueBubbles) emit(evt imessage.Event) {
	select {
	case bb.events <- evt:
	default:
		bb.log.Warn().Type("event", evt).Msg("Incoming event buffer is full, dropping event")
	}
}

// emitReceiptOrDelivery reports that message was read or, failing that, delivered.
func (bb *blueBubbles) emitReceiptOrDelivery(message *imessage.Message) {
	switch {
	case message.IsRead:
		bb.emit(&imessage.ReadReceipt{
			SenderGUID: message.ChatGUID,
			IsFromMe:   !message.IsFromMe,
			ChatGUID:   message.ChatGUID,
			ReadUpTo:   message.GUID,
			ReadAt:     message.ReadAt,
		})
	case message.IsDelivered:
		bb.emit(&imessage.SendMessageStatus{
			GUID:     message.GUID,
			ChatGUID: message.ChatGUID,
			Status:   "delivered",
			Service:  imessage.ParseIdentifier(message.ChatGUID).Service,
		})
	}
}

// isEmptyEditedMessage reports whether raw is an empty-content edit used by
// some macOS versions to represent an unsend (date_retracted stays 0).
func isEmptyEditedMessage(raw Message) bool {
	return raw.DateEdited != 0 &&
		raw.DateRetracted == 0 &&
		imessage.ItemType(raw.ItemType) == imessage.ItemTypeMessage &&
		raw.Text == "" &&
		raw.Subject == "" &&
		countEffectiveAttachments(raw.Attachments) == 0 &&
		raw.AssociatedMessageGUID == ""
}

// messageOp classifies data for in-flight edit tracking.
func messageOp(data Message) (inflightMessageOpKind, int64) {
	switch {
	case data.DateRetracted != 0:
		return inflightOpRetraction, 0
	case data.DateEdited != 0:
		return inflightOpEdit, data.DateEdited
	}
	return inflightOpMessage, 0
}

func (bb *blueBubbles) handleNewMessage(data Message) error {
	if imessage.ItemType(data.ItemType) == imessage.ItemTypeName && len(data.Chats) > 0 &&
		bb.echoes.consume("rename:"+data.Chats[0].GUID, data.GroupTitle) {
		bb.log.Debug().Str("chatGUID", data.Chats[0].GUID).Str("groupTitle", data.GroupTitle).Msg("Suppressing echo of Matrix-initiated group rename")
		return nil
	}

	message, err := bb.convertBBMessageToiMessage(data)
	if err != nil {
		return err
	}
	kind, editTS := messageOp(data)
	if ok, err := bb.enqueueIncomingMessage(message, kind, editTS, false); !ok {
		bb.log.Warn().Err(err).Msg("Incoming message buffer is full")
	}
	// Edits and unsends are handled as messages; only plain messages carry receipts.
	if !message.IsEdited && !message.IsRetracted {
		bb.emitReceiptOrDelivery(message)
	}
	return nil
}

func (bb *blueBubbles) handleMessageSendError(data Message) {
	if data.GUID == "" || len(data.Chats) == 0 || data.Chats[0].GUID == "" {
		return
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
	bb.emit(&imessage.SendMessageStatus{
		GUID:       data.GUID,
		ChatGUID:   chatGUID,
		Status:     "failed",
		Service:    service,
		StatusCode: strconv.Itoa(data.Error),
		Message:    errMsg,
	})
}

func (bb *blueBubbles) handleMessageUpdated(data Message) error {
	isRetracted := data.DateRetracted != 0
	isEmptyEdit := isEmptyEditedMessage(data)
	isNewEdit := false
	if data.DateEdited != 0 {
		switch {
		case bb.echoes.consume("edit:"+data.GUID, data.Text):
			// Echo of our own Matrix-initiated edit (arrived before HTTP response or without dateEdited in response).
			bb.markEdited(data.GUID, data.DateEdited)
		case isEmptyEdit && bb.echoes.consume("unsend:"+data.GUID, ""):
			// Echo of our own Matrix-initiated unsend on macOS versions that edit to empty.
			bb.markEdited(data.GUID, data.DateEdited)
		default:
			isNewEdit = bb.isNewEdit(data.GUID, data.DateEdited)
		}
	}

	// Only download attachments when forwarding a genuine new edit that may re-upload
	// a single combined attachment+caption; delivery/read/retract updates, suppressed
	// echoes, and caption-only edits do not need media fetched to disk.
	downloadAttachments := isNewEdit && !isRetracted && bb.shouldDownloadEditAttachments(countEffectiveAttachments(data.Attachments))
	message, err := bb.convertBBMessageToiMessageWithOptions(data, downloadAttachments)
	if err != nil {
		return err
	}

	if isNewEdit || isRetracted {
		kind, editTS := messageOp(data)
		if ok, err := bb.enqueueIncomingMessage(message, kind, editTS, false); !ok {
			bb.log.Warn().Err(err).Msg("Incoming message buffer is full")
		}
	}
	if !isRetracted && !isEmptyEdit {
		bb.emitReceiptOrDelivery(message)
	}
	return nil
}

func (bb *blueBubbles) handleChatChanged(data Message) error {
	if len(data.Chats) == 0 || data.Chats[0].GUID == "" {
		return errors.New("chat update event has no chat GUID")
	}
	bb.emit(bb.convertBBChatToiMessageChat(data.Chats[0]))
	return nil
}

func (bb *blueBubbles) handleChatReadStatusChanged(rec MessageReadResponse) {
	if !rec.Read || rec.ChatGUID == "" {
		return
	}
	chat, err := bb.getChat(rec.ChatGUID)
	if err != nil {
		return
	}
	if chat.LastMessage == nil {
		bb.log.Warn().Str("chatID", rec.ChatGUID).Msg("Chat info is missing last message")
		return
	}
	// chat-read-status-changed fires when the local BlueBubbles user marks a chat read/unread.
	now := time.Now()
	bb.emit(&imessage.ReadReceipt{
		SenderGUID:     rec.ChatGUID,
		IsFromMe:       true,
		ChatGUID:       rec.ChatGUID,
		ReadUpTo:       chat.LastMessage.GUID,
		ReadAt:         now,
		JSONUnixReadAt: timeToFloat(now),
	})
}
