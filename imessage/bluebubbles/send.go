package bluebubbles

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/mautrix-imessage/imessage"
)

func buildSendResponse(chatID string, msg Message) *imessage.SendResponse {
	service := msg.Handle.Service
	if service == "" {
		service = imessage.ParseIdentifier(chatID).Service
	}
	respChatGUID := chatID
	if len(msg.Chats) > 0 && msg.Chats[0].GUID != "" {
		respChatGUID = msg.Chats[0].GUID
	}
	return &imessage.SendResponse{
		GUID:     msg.GUID,
		Service:  service,
		ChatGUID: respChatGUID,
		Time:     time.UnixMilli(msg.DateCreated),
	}
}

func (bb *blueBubbles) SendMessage(chatID, text string, replyTo string, replyToPart int, metadata imessage.MessageMetadata) (*imessage.SendResponse, error) {
	bb.log.Trace().Str("chatID", chatID).Str("text", text).Str("replyTo", replyTo).Int("replyToPart", replyToPart).Interface("metadata", metadata).Msg("SendMessage")

	privateAPI := bb.usingPrivateAPI.Load()
	var method string
	if privateAPI {
		method = "private-api"
	} else {
		// we have to use apple-script and send a second message
		method = "apple-script"
	}

	request := SendTextRequest{
		ChatGUID: chatID,
		Method:   method,
		Message:  text,
		TempGUID: fmt.Sprintf("temp-%s", RandString(8)),
		DDScan:   privateAPI && textContainsURL(text),
	}
	if replyTo != "" {
		request.SelectedMessageGUID = replyTo
		request.PartIndex = replyToPart
	}

	var res SendTextResponse

	err := bb.apiSendPost("/api/v1/message/text", request, &res)
	if err != nil {
		bb.log.Error().Err(err).Any("response", res).Msg("Failure when sending message to BlueBubbles")
		return nil, err
	}

	if res.Status != 200 {
		bb.log.Error().Int64("statusCode", res.Status).Any("response", res).Msg("Failure when sending message to BlueBubbles")
		return nil, fmt.Errorf("could not send message (status %d: %s)", res.Status, res.Message)
	}

	return buildSendResponse(chatID, res.Data), nil
}

func (bb *blueBubbles) UnsendMessage(chatID, targetGUID string, targetPart int) (*imessage.SendResponse, error) {
	bb.log.Trace().Str("chatID", chatID).Str("targetGUID", targetGUID).Int("targetPart", targetPart).Msg("UnsendMessage")

	if !bb.usingPrivateAPI.Load() {
		bb.log.Warn().Str("chatID", chatID).Str("targetGUID", targetGUID).Int("targetPart", targetPart).Msg("The private-api isn't enabled in BlueBubbles, can't unsend message")
		return nil, errors.ErrUnsupported
	}

	request := UnsendMessage{
		PartIndex: targetPart,
	}

	var res UnsendMessageResponse

	err := bb.apiSendPost("/api/v1/message/"+targetGUID+"/unsend", request, &res)
	if err != nil {
		bb.log.Error().Err(err).Any("response", res).Msg("Failure when unsending message in BlueBubbles")
		return nil, err
	}

	if res.Status != 200 {
		bb.log.Error().Int64("statusCode", res.Status).Any("response", res).Msg("Failure when unsending message in BlueBubbles")
		return nil, fmt.Errorf("could not unsend message (status %d: %s)", res.Status, res.Message)
	}

	return buildSendResponse(chatID, res.Data), nil
}

func (bb *blueBubbles) EditMessage(chatID string, targetGUID string, newText string, targetPart int) (*imessage.SendResponse, error) {
	bb.log.Trace().Str("chatID", chatID).Str("targetGUID", targetGUID).Str("newText", newText).Int("targetPart", targetPart).Msg("EditMessage")

	if !bb.usingPrivateAPI.Load() {
		bb.log.Warn().Str("chatID", chatID).Str("targetGUID", targetGUID).Str("newText", newText).Int("targetPart", targetPart).Msg("The private-api isn't enabled in BlueBubbles, can't edit message")
		return nil, errors.ErrUnsupported
	}

	request := EditMessage{
		EditedMessage:                 newText,
		BackwardsCompatibilityMessage: "Edited to \"" + newText + "\"",
		PartIndex:                     targetPart,
	}

	// Record a pending own edit before the POST so an updated-message echo that arrives
	// before the HTTP response (or when the response omits dateEdited) is still suppressed.
	bb.setPendingEdit(targetGUID, newText)

	var res EditMessageResponse

	err := bb.apiSendPost("/api/v1/message/"+targetGUID+"/edit", request, &res)
	if err != nil {
		bb.clearPendingEdit(targetGUID, newText)
		bb.log.Error().Err(err).Any("response", res).Msg("Failure when editing message in BlueBubbles")
		return nil, err
	}

	if res.Status != 200 {
		bb.clearPendingEdit(targetGUID, newText)
		bb.log.Error().Int64("statusCode", res.Status).Any("response", res).Msg("Failure when editing message in BlueBubbles")
		return nil, fmt.Errorf("could not edit message (status %d: %s)", res.Status, res.Message)
	}

	// Mark this edit timestamp as already processed (if returned) so BlueBubbles's
	// updated-message echo does not bridge our own Matrix edit back as a duplicate m.replace.
	if res.Data.DateEdited != 0 {
		bb.markEdited(targetGUID, res.Data.DateEdited)
		if res.Data.GUID != "" && res.Data.GUID != targetGUID {
			bb.markEdited(res.Data.GUID, res.Data.DateEdited)
		}
		bb.clearPendingEdit(targetGUID, newText)
	}

	return buildSendResponse(chatID, res.Data), nil
}

func (bb *blueBubbles) SendFile(chatID, text, filename string, pathOnDisk string, replyTo string, replyToPart int, mimeType string, voiceMemo bool, metadata imessage.MessageMetadata) (*imessage.SendResponse, error) {
	bb.log.Trace().Str("chatID", chatID).Str("text", text).Str("filename", filename).Str("pathOnDisk", pathOnDisk).Str("replyTo", replyTo).Int("replyToPart", replyToPart).Str("mimeType", mimeType).Bool("voiceMemo", voiceMemo).Interface("metadata", metadata).Msg("SendFile")

	attachment, err := os.ReadFile(pathOnDisk) //nolint:gosec // G304: pathOnDisk is the bridge's own temp file from SendFilePrepare
	if err != nil {
		return nil, err
	}

	if filename == "" {
		filename = filepath.Base(pathOnDisk)
	}
	if filename == "" || filename == "." || filename == "/" {
		filename = "attachment"
	}

	bb.log.Info().Int("attachmentSize", len(attachment)).Str("filename", filename).Msg("Read attachment from disk")

	// Snapshot Private API mode once so method, subject, and fallback caption stay consistent.
	privateAPI := bb.usingPrivateAPI.Load()
	var method string
	if privateAPI {
		method = "private-api"
	} else {
		// we have to use apple-script and send a second message if there's a caption
		method = "apple-script"
	}

	formData := map[string]interface{}{
		"chatGuid":       chatID,
		"tempGuid":       fmt.Sprintf("temp-%s", RandString(8)),
		"name":           filename,
		"method":         method,
		"attachment":     formFile{Filename: filename, Data: attachment},
		"isAudioMessage": voiceMemo,
	}

	if replyTo != "" {
		formData["selectedMessageGuid"] = replyTo
		formData["partIndex"] = replyToPart
	}

	if privateAPI && text != "" {
		formData["subject"] = text
	}

	path := "/api/v1/message/attachment"

	var response SendTextResponse
	if err := bb.apiPostAsFormData(path, formData, &response); err != nil {
		return nil, err
	}

	if response.Status != 200 {
		bb.log.Error().Int64("statusCode", response.Status).Any("response", response).Msg("Failure when sending attachment to BlueBubbles")
		return nil, fmt.Errorf("could not send attachment (status %d: %s)", response.Status, response.Message)
	}

	if !privateAPI && text != "" {
		if _, err := bb.SendMessage(chatID, text, replyTo, replyToPart, nil); err != nil {
			bb.log.Warn().Err(err).Str("chatID", chatID).Msg("Failed to send caption text after attachment")
		}
	}

	return buildSendResponse(chatID, response.Data), nil
}

func (bb *blueBubbles) sendReaction(chatID, targetGUID string, targetPart int, reaction string, remove bool) (*imessage.SendResponse, error) {
	if !bb.usingPrivateAPI.Load() {
		bb.log.Warn().Str("chatID", chatID).Str("targetGUID", targetGUID).Str("reaction", reaction).Bool("remove", remove).Msg("The private-api isn't enabled in BlueBubbles, can't send tapback")
		return nil, errors.ErrUnsupported
	}

	if reaction == "" {
		return nil, errors.New("empty tapback reaction")
	}

	if remove && !strings.HasPrefix(reaction, "-") {
		reaction = "-" + reaction
	}

	request := SendReactionRequest{
		ChatGUID:            chatID,
		SelectedMessageGUID: targetGUID,
		PartIndex:           targetPart,
		Reaction:            reaction,
	}

	var res SendReactionResponse

	err := bb.apiSendPost("/api/v1/message/react", request, &res)
	if err != nil {
		return nil, err
	}

	if res.Status != 200 {
		bb.log.Error().Any("response", res).Msg("Failure when sending reaction to BlueBubbles")
		return nil, fmt.Errorf("could not send reaction (status %d: %s)", res.Status, res.Message)
	}

	return buildSendResponse(chatID, res.Data), nil
}

func (bb *blueBubbles) SendTapback(chatID, targetGUID string, targetPart int, tapback imessage.TapbackType, remove bool) (*imessage.SendResponse, error) {
	bb.log.Trace().Str("chatID", chatID).Str("targetGUID", targetGUID).Int("targetPart", targetPart).Interface("tapback", tapback).Bool("remove", remove).Msg("SendTapback")
	return bb.sendReaction(chatID, targetGUID, targetPart, tapback.Name(), remove)
}

func (bb *blueBubbles) SendCustomEmojiTapback(chatID, targetGUID string, targetPart int, emoji string, remove bool) (*imessage.SendResponse, error) {
	bb.log.Trace().Str("chatID", chatID).Str("targetGUID", targetGUID).Int("targetPart", targetPart).Str("emoji", emoji).Bool("remove", remove).Msg("SendCustomEmojiTapback")
	if !bb.supportsCustomEmojiTapbacks.Load() {
		return nil, fmt.Errorf("%w: BlueBubbles server /api/v1/message/react does not support custom emoji reactions", errors.ErrUnsupported)
	}
	if !imessage.IsValidCustomEmoji(emoji) {
		return nil, fmt.Errorf("invalid custom emoji reaction %q", emoji)
	}
	return bb.sendReaction(chatID, targetGUID, targetPart, emoji, remove)
}

func (bb *blueBubbles) SendTypingNotification(chatID string, typing bool) error {
	bb.log.Trace().Str("chatID", chatID).Bool("typing", typing).Msg("SendTypingNotification")

	if !bb.usingPrivateAPI.Load() {
		bb.log.Warn().Str("chatID", chatID).Bool("typing", typing).Msg("The private-api isn't enabled in BlueBubbles, can't send typing notification")
		return errors.ErrUnsupported
	}

	var res TypingResponse
	var err error

	if typing {
		err = bb.apiPost(fmt.Sprintf("/api/v1/chat/%s/typing", chatID), nil, &res)
	} else {
		err = bb.apiDelete(fmt.Sprintf("/api/v1/chat/%s/typing", chatID), nil, &res)
	}

	if err != nil {
		return err
	}

	if res.Status != 200 {
		bb.log.Error().Any("response", res).Str("chatID", chatID).Bool("typing", typing).Msg("Failure when updating typing status")

		return errors.New("could not update typing status")
	}

	bb.log.Trace().Str("chatID", chatID).Bool("typing", typing).Msg("Update typing status")

	return nil
}

var letterRunes = []rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")

func RandString(n int) string {
	b := make([]rune, n)
	for i := range b {
		b[i] = letterRunes[rand.Intn(len(letterRunes))]
	}
	return string(b)
}
