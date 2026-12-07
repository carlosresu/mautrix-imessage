package bluebubbles

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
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
	bb.services.set(message.ChatGUID, message.Service)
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

	message.Tapback = bb.convertTapback(bbMessage)
	message.Attachments = bb.convertAttachments(bbMessage.Attachments, downloadAttachments)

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
	message.Attachments = slices.DeleteFunc(message.Attachments, func(a *imessage.Attachment) bool { return a == nil })
	if len(message.Attachments) == 0 {
		message.Attachments = nil
	}

	message.ThreadID = bbMessage.Chats[0].GroupID

	return &message, nil
}

// convertTapback returns the tapback (classic, or iOS 18 / macOS Sequoia
// custom emoji) bbMessage carries, if any.
func (bb *blueBubbles) convertTapback(bbMessage Message) *imessage.Tapback {
	if bbMessage.AssociatedMessageGUID == "" || (bbMessage.AssociatedMessageType == "" && bbMessage.AssociatedMessageEmoji == "") {
		return nil
	}
	tbType, customEmoji := bb.convertBBTapbackToImessageTapback(string(bbMessage.AssociatedMessageType), bbMessage.AssociatedMessageEmoji)
	isRemove := tbType >= 3000 && tbType < 4000
	isCustomEmoji := tbType == imessage.TapbackCustomEmoji || tbType == imessage.TapbackCustomEmoji+imessage.TapbackRemoveOffset
	if tbType == 0 || (isCustomEmoji && customEmoji == "" && !isRemove) {
		return nil
	}
	tb := &imessage.Tapback{
		TargetGUID:  bbMessage.AssociatedMessageGUID,
		Type:        tbType,
		CustomEmoji: customEmoji,
	}
	if _, err := tb.Parse(); err != nil && !errors.Is(err, imessage.ErrUnknownTapbackTargetType) {
		bb.log.Debug().Err(err).Str("associatedMessageGuid", bbMessage.AssociatedMessageGUID).Msg("Failed to parse tapback target GUID")
		return nil
	}
	return tb
}

// convertAttachments keeps each attachment at its source part index, even when
// its download fails, so surviving parts don't shift and attachment-only
// messages aren't mistaken for retractions. Empty hidden plugin payloads leave
// a nil slot until rich-link substitute indices have been resolved.
func (bb *blueBubbles) convertAttachments(bbAttachments []Attachment, download bool) []*imessage.Attachment {
	if len(bbAttachments) == 0 {
		return nil
	}
	out := make([]*imessage.Attachment, len(bbAttachments))
	for i, bbAttachment := range bbAttachments {
		if isEmptyHiddenPluginPayload(bbAttachment) {
			continue
		}
		listed := &imessage.Attachment{
			GUID:     bbAttachment.GUID,
			FileName: bbAttachment.TransferName,
			MimeType: bbAttachment.MimeType,
		}
		out[i] = listed
		if !download {
			continue
		}
		downloaded, err := bb.downloadAttachment(bbAttachment.GUID, &bbAttachment)
		if err != nil {
			bb.log.Err(err).Str("attachmentGUID", bbAttachment.GUID).Msg("Failed to download attachment")
			listed.DownloadError = err.Error()
			continue
		}
		out[i] = downloaded
	}
	return out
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

func (bb *blueBubbles) convertBBChatToiMessageChat(bbChat Chat) *imessage.ChatInfo {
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
	bb.services.set(bbChat.GUID, service)

	return &imessage.ChatInfo{
		JSONChatGUID: bbChat.GUID,
		Identifier:   parsed,
		DisplayName:  bbChat.DisplayName,
		Members:      members,
		ThreadID:     bbChat.GroupID,
		Service:      service,
	}
}

// downloadAttachment saves attachment guid to a temp file. metadata is the
// attachment as listed on its message, if known; it improves the log when the
// download fails.
func (bb *blueBubbles) downloadAttachment(guid string, metadata *Attachment) (*imessage.Attachment, error) {
	info, err := call[Attachment](bb, apiRequest{method: http.MethodGet, path: "/api/v1/attachment/" + guid, quiet: true})
	if err != nil {
		return nil, bb.downloadFailed(guid, metadata, nil, err, "Failed to get attachment from BlueBubbles")
	}
	// The download skips bbRequestLock: a large file mustn't hold up sends.
	resp, err := bb.open(apiRequest{
		method:   http.MethodGet,
		path:     "/api/v1/attachment/" + guid + "/download",
		client:   clientMedia,
		unlocked: true,
		quiet:    true,
	})
	if err != nil {
		return nil, bb.downloadFailed(guid, metadata, &info.Data, err, "BlueBubbles attachment download failed")
	}
	defer resp.Body.Close()

	tempFile, err := os.CreateTemp("", "bb-attachment-*")
	if err != nil {
		bb.log.Error().Err(err).Str("guid", guid).Msg("Error creating temp file")
		return nil, err
	}
	_, copyErr := io.Copy(tempFile, resp.Body)
	closeErr := tempFile.Close()
	if copyErr != nil || closeErr != nil {
		bb.removeTempFile(tempFile.Name())
	}
	if copyErr != nil {
		return nil, bb.downloadFailed(guid, metadata, &info.Data, copyErr, "Error copying response body to temp file")
	}
	if closeErr != nil {
		bb.log.Error().Err(closeErr).Str("guid", guid).Msg("Error closing temp file")
		return nil, closeErr
	}
	return &imessage.Attachment{
		GUID:       guid,
		PathOnDisk: tempFile.Name(),
		FileName:   info.Data.TransferName,
		MimeType:   info.Data.MimeType,
		IsTemp:     true,
	}, nil
}

// downloadFailed sanitizes err and logs it. A timeout or transfer state 0
// usually means the file is in iCloud and not downloaded to the Mac, so those
// get a warning that says so instead of an error.
func (bb *blueBubbles) downloadFailed(guid string, metadata, info *Attachment, err error, msg string) error {
	err = bb.sanitizeError(err)
	var fileName string
	transferState, stateKnown := 0, false
	if info != nil {
		fileName, transferState, stateKnown = info.TransferName, info.TransferState, true
	}
	if metadata != nil {
		if fileName == "" {
			fileName = metadata.TransferName
		}
		if !stateKnown {
			transferState, stateKnown = metadata.TransferState, true
		}
	}
	timedOut := isTimeoutError(err)
	if !timedOut && (!stateKnown || transferState != 0) {
		bb.log.Error().Err(err).Str("guid", guid).Msg(msg)
		return err
	}
	warnMsg := "Attachment download failed; file may be iCloud-only and not downloaded locally"
	if timedOut {
		warnMsg = "Attachment download timed out; file may be iCloud-only or not downloaded locally"
	}
	bb.log.Warn().Err(err).Str("attachmentGUID", guid).Str("fileName", fileName).Int("transferState", transferState).Msg(warnMsg)
	return err
}

func timeToFloat(time time.Time) float64 {
	if time.IsZero() {
		return 0
	}
	return float64(time.Unix()) + float64(time.Nanosecond())/1e9
}
