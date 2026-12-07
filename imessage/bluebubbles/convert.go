package bluebubbles

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/mautrix-imessage/imessage"
)

func parseThreadOriginatorPart(part string) (int, error) {
	trimmed := strings.TrimSpace(part)
	if trimmed == "" {
		return 0, nil
	}
	parts := strings.Split(trimmed, ":")
	return strconv.Atoi(parts[0])
}

func isEmptyHiddenPluginPayload(attachment Attachment) bool {
	if !attachment.HideAttachment || attachment.totalBytesMissing || attachment.TotalBytes != 0 {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(attachment.TransferName))
	uti := strings.ToLower(strings.TrimSpace(attachment.UTI))
	return strings.HasSuffix(name, ".pluginpayloadattachment") ||
		strings.Contains(uti, "pluginpayloadattachment")
}

func countEffectiveAttachments(attachments []Attachment) int {
	n := 0
	for _, att := range attachments {
		if !isEmptyHiddenPluginPayload(att) {
			n++
		}
	}
	return n
}

func (bb *blueBubbles) convertBBMessageToiMessage(bbMessage Message) (*imessage.Message, error) {
	return bb.convertBBMessageToiMessageWithOptions(bbMessage, true)
}

func (bb *blueBubbles) convertBBMessageToiMessageWithOptions(bbMessage Message, downloadAttachments bool) (*imessage.Message, error) {
	if len(bbMessage.Chats) == 0 || bbMessage.Chats[0].GUID == "" {
		return nil, fmt.Errorf("BlueBubbles message %s has no chat GUID", bbMessage.GUID)
	}

	var message imessage.Message

	// Convert bluebubbles.Message to imessage.Message
	message.GUID = bbMessage.GUID
	message.Time = time.UnixMilli(bbMessage.DateCreated)
	message.Subject = bbMessage.Subject
	message.Text = bbMessage.Text
	message.ChatGUID = bbMessage.Chats[0].GUID

	// bbMessage.Handle seems to always be the other person,
	// so the sender/target depends on whether the message is from you
	if bbMessage.IsFromMe {
		message.JSONTargetGUID = bbMessage.Handle.Address
		message.Target = imessage.Identifier{
			LocalID: bbMessage.Handle.Address,
			Service: bbMessage.Handle.Service,
			IsGroup: false,
		}
	} else {
		message.JSONSenderGUID = bbMessage.Handle.Address
		message.Sender = imessage.Identifier{
			LocalID: bbMessage.Handle.Address,
			Service: bbMessage.Handle.Service,
			IsGroup: false,
		}
	}

	message.Service = bbMessage.Handle.Service
	if message.Service == "" {
		message.Service = imessage.ParseIdentifier(message.ChatGUID).Service
	}
	if message.Service != "" && message.Service != "any" {
		bb.setChatService(message.ChatGUID, message.Service)
	}
	message.IsFromMe = bbMessage.IsFromMe
	message.IsRead = bbMessage.DateRead != 0
	if message.IsRead {
		message.ReadAt = time.UnixMilli(bbMessage.DateRead)
	}
	message.IsDelivered = bbMessage.DateDelivered != 0
	message.IsSent = bbMessage.DateCreated != 0 // assume yes because we made it to this part of the code
	message.IsEmote = false                     // emojis seem to send either way, and BB doesn't say whether there is one or not
	message.IsAudioMessage = bbMessage.IsAudioMessage
	message.IsEdited = bbMessage.DateEdited != 0
	message.IsRetracted = bbMessage.DateRetracted != 0

	message.ReplyToGUID = bbMessage.ThreadOriginatorGUID
	if bbMessage.ThreadOriginatorPart != "" {
		replyPart, err := parseThreadOriginatorPart(bbMessage.ThreadOriginatorPart)
		if err != nil {
			bb.log.Debug().Err(err).Str("threadOriginatorPart", bbMessage.ThreadOriginatorPart).Msg("Unable to parse ThreadOriginatorPart")
		} else {
			message.ReplyToPart = replyPart
		}
	}

	// Tapbacks (classic 6 + iOS 18 / macOS Sequoia custom emoji tapbacks)
	if bbMessage.AssociatedMessageGUID != "" &&
		(bbMessage.AssociatedMessageType != "" || bbMessage.AssociatedMessageEmoji != "") {
		tbType, customEmoji := bb.convertBBTapbackToImessageTapback(string(bbMessage.AssociatedMessageType), bbMessage.AssociatedMessageEmoji)
		if tbType != 0 {
			isRemove := tbType >= 3000 && tbType < 4000
			isCustomEmoji := tbType == imessage.TapbackCustomEmoji || tbType == imessage.TapbackCustomEmoji+imessage.TapbackRemoveOffset
			if !isCustomEmoji || customEmoji != "" || isRemove {
				tb := &imessage.Tapback{
					TargetGUID:  bbMessage.AssociatedMessageGUID,
					Type:        tbType,
					CustomEmoji: customEmoji,
				}
				if _, parseErr := tb.Parse(); parseErr != nil {
					if !errors.Is(parseErr, imessage.ErrUnknownTapbackTargetType) {
						bb.log.Debug().Err(parseErr).Str("associatedMessageGuid", bbMessage.AssociatedMessageGUID).Msg("Failed to parse tapback target GUID")
						tb = nil
					}
				}
				message.Tapback = tb
			}
		}
	}

	// Attachments: preserve exact source part indices even when a download fails
	// so surviving parts do not shift and attachment-only messages are not mistaken
	// for retractions. (Rich link preview attachments are stripped below once
	// folded into message.RichLink.)
	if len(bbMessage.Attachments) > 0 {
		message.Attachments = make([]*imessage.Attachment, len(bbMessage.Attachments))
		for i, bbAttachment := range bbMessage.Attachments {
			if isEmptyHiddenPluginPayload(bbAttachment) {
				// Leave a nil slot until rich-link substitute indices have been resolved.
				continue
			}
			if !downloadAttachments {
				message.Attachments[i] = &imessage.Attachment{
					GUID:     bbAttachment.GUID,
					FileName: bbAttachment.TransferName,
					MimeType: bbAttachment.MimeType,
				}
				continue
			}
			downloaded, err := bb.downloadAttachmentWithMetadata(bbAttachment.GUID, &bbAttachment)
			if err != nil {
				bb.log.Err(err).Str("attachmentGUID", bbAttachment.GUID).Msg("Failed to download attachment")
				message.Attachments[i] = &imessage.Attachment{
					GUID:          bbAttachment.GUID,
					FileName:      bbAttachment.TransferName,
					MimeType:      bbAttachment.MimeType,
					DownloadError: err.Error(),
				}
				continue
			}

			message.Attachments[i] = downloaded
		}
	}

	// Group name, member, and avatar changes all come through as messages
	// with a special ItemType to denote it isn't a regular message
	message.ItemType = imessage.ItemType(bbMessage.ItemType)

	// Changes based on the ItemType, but denotes user or icon add vs remove actions
	message.GroupActionType = imessage.GroupActionType(bbMessage.GroupActionType)
	message.NewGroupName = bbMessage.GroupTitle

	if parsedRL := parseRichLinkPayload(bbMessage); parsedRL != nil {
		bb.applyRichLinkAttachments(bbMessage, parsedRL, &message)
	}

	// Rich-link processing above needs the original attachment indices. Only now
	// remove the nil slots belonging to skipped empty plugin payloads (in both
	// download and metadata-only modes so edit attachment counts match delivery).
	if len(message.Attachments) > 0 {
		remaining := message.Attachments[:0]
		for _, attachment := range message.Attachments {
			if attachment != nil {
				remaining = append(remaining, attachment)
			}
		}
		if len(remaining) == 0 {
			message.Attachments = nil
		} else {
			message.Attachments = remaining
		}
	}

	message.ThreadID = bbMessage.Chats[0].GroupID

	return &message, nil
}

func (bb *blueBubbles) convertBBTapbackToImessageTapback(associatedMessageType, associatedMessageEmoji string) (tbType imessage.TapbackType, customEmoji string) {
	trimmed := strings.TrimSpace(associatedMessageType)
	raw := strings.ToLower(trimmed)

	// Numeric associated message types (2000-2006 add, 3000-3006 remove)
	if n, err := strconv.Atoi(raw); err == nil {
		if (n >= 2000 && n <= 2006) || (n >= 3000 && n <= 3006) {
			tbType = imessage.TapbackType(n)
			if n == int(imessage.TapbackCustomEmoji) || n == int(imessage.TapbackCustomEmoji+imessage.TapbackRemoveOffset) {
				customEmoji = associatedMessageEmoji
			}
			return tbType, customEmoji
		}
		return 0, ""
	}

	remove := strings.HasPrefix(raw, "-")
	name := strings.TrimPrefix(raw, "-")

	switch name {
	case "love", "loved":
		tbType = imessage.TapbackLove
	case "dislike", "disliked":
		tbType = imessage.TapbackDislike
	case "like", "liked":
		tbType = imessage.TapbackLike
	case "laugh", "laughed":
		tbType = imessage.TapbackLaugh
	case "emphasize", "emphasized", "emphasis":
		tbType = imessage.TapbackEmphasis
	case "question", "questioned":
		tbType = imessage.TapbackQuestion
	case "emoji":
		tbType = imessage.TapbackCustomEmoji
		customEmoji = associatedMessageEmoji
	default:
		if associatedMessageEmoji != "" {
			tbType = imessage.TapbackCustomEmoji
			customEmoji = associatedMessageEmoji
		} else {
			// Some BlueBubbles builds send the Unicode emoji directly in
			// associatedMessageType (e.g. "🔥" or "-🔥").
			direct := strings.TrimPrefix(trimmed, "-")
			if !imessage.IsValidCustomEmoji(direct) {
				return 0, ""
			}
			tbType = imessage.TapbackCustomEmoji
			customEmoji = direct
		}
	}

	if remove {
		tbType += imessage.TapbackRemoveOffset
	}
	return tbType, customEmoji
}

func (bb *blueBubbles) convertBBChatToiMessageChat(bbChat Chat) (*imessage.ChatInfo, error) {
	members := make([]string, len(bbChat.Participants))

	for i, participant := range bbChat.Participants {
		members[i] = participant.Address
	}

	parsed := imessage.ParseIdentifier(bbChat.GUID)
	service := parsed.Service
	if bbChat.LastMessage != nil && bbChat.LastMessage.Handle.Service != "" && bbChat.LastMessage.Handle.Service != "any" {
		service = bbChat.LastMessage.Handle.Service
	} else if service == "any" {
		service = ""
	}
	if service != "" {
		bb.setChatService(bbChat.GUID, service)
	}

	chatInfo := &imessage.ChatInfo{
		JSONChatGUID: bbChat.GUID,
		Identifier:   parsed,
		DisplayName:  bbChat.DisplayName,
		Members:      members,
		ThreadID:     bbChat.GroupID,
		Service:      service,
	}

	return chatInfo, nil
}

func (bb *blueBubbles) downloadAttachment(guid string) (*imessage.Attachment, error) {
	return bb.downloadAttachmentWithMetadata(guid, nil)
}

func (bb *blueBubbles) downloadAttachmentWithMetadata(guid string, metadata *Attachment) (attachment *imessage.Attachment, err error) {
	var attachmentResponse AttachmentResponse
	infoReceived := false
	localIOFailure := false
	failureMsg := ""
	defer func() {
		if err == nil {
			return
		}
		err = bb.sanitizeError(err)
		fileName := attachmentResponse.Data.TransferName
		transferState := attachmentResponse.Data.TransferState
		if metadata != nil {
			if fileName == "" {
				fileName = metadata.TransferName
			}
			if !infoReceived {
				transferState = metadata.TransferState
			}
		}
		timedOut := !localIOFailure && isTimeoutError(err)
		iCloudState := !localIOFailure && (metadata != nil || infoReceived) && transferState == 0
		if timedOut || iCloudState {
			warnMsg := "Attachment download failed; file may be iCloud-only and not downloaded locally"
			if timedOut {
				warnMsg = "Attachment download timed out; file may be iCloud-only or not downloaded locally"
			}
			bb.log.Warn().
				Err(err).
				Str("attachmentGUID", guid).
				Str("fileName", fileName).
				Int("transferState", transferState).
				Msg(warnMsg)
			return
		}
		if failureMsg != "" {
			bb.log.Error().Err(err).Str("guid", guid).Msg(failureMsg)
		}
	}()

	bb.log.Trace().Str("guid", guid).Msg("downloadAttachment")

	err = bb.apiGet(fmt.Sprintf("/api/v1/attachment/%s", guid), nil, &attachmentResponse)
	if err != nil {
		failureMsg = "Failed to get attachment from BlueBubbles"
		return nil, err
	}
	infoReceived = true

	downloadPath := fmt.Sprintf("/api/v1/attachment/%s/download", guid)
	reqURL, err := bb.apiURL(downloadPath, nil)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(bb.context(), http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}

	response, err := bb.getHTTPClient(clientMedia).Do(req)
	if err != nil {
		failureMsg = "Error downloading attachment from BlueBubbles"
		return nil, err
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		bodySnippet, readErr := io.ReadAll(io.LimitReader(response.Body, 256))
		if readErr != nil {
			bb.log.Debug().Err(readErr).Msg("Failed to read error body of attachment download")
		}
		err = checkHTTPStatus(http.MethodGet, downloadPath, response, bodySnippet)
		failureMsg = "BlueBubbles attachment download failed"
		return nil, err
	}

	tempFile, err := os.CreateTemp(os.TempDir(), "bb-attachment-*")
	if err != nil {
		localIOFailure = true
		failureMsg = "Error creating temp file"
		return nil, err
	}
	tempPath := tempFile.Name()

	_, copyErr := io.Copy(tempFile, response.Body)
	closeErr := tempFile.Close()
	if copyErr != nil {
		bb.removeTempFile(tempPath)
		failureMsg = "Error copying response body to temp file"
		return nil, copyErr
	}
	if closeErr != nil {
		bb.removeTempFile(tempPath)
		localIOFailure = true
		failureMsg = "Error closing temp file"
		return nil, closeErr
	}

	return &imessage.Attachment{
		GUID:       guid,
		PathOnDisk: tempPath,
		FileName:   attachmentResponse.Data.TransferName,
		MimeType:   attachmentResponse.Data.MimeType,
		IsTemp:     true,
	}, nil
}

func timeToFloat(time time.Time) float64 {
	if time.IsZero() {
		return 0
	}
	return float64(time.Unix()) + float64(time.Nanosecond())/1e9
}
