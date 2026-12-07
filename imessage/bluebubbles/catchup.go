package bluebubbles

import (
	"time"
)

func (bb *blueBubbles) computeCatchUpSince(disconnectedAtNano int64, now time.Time) time.Time {
	overlap := bb.catchUpOverlap
	if overlap <= 0 {
		readTimeout := time.Duration(bb.wsReadTimeout.Load())
		if readTimeout <= 0 {
			readTimeout = defaultWSReadTimeout
		}
		overlap = readTimeout + defaultCatchUpExtraMargin
	}
	base := now
	if disconnectedAtNano > 0 {
		base = time.Unix(0, disconnectedAtNano)
	}
	return base.Add(-overlap)
}

func (bb *blueBubbles) getChatsWithActivityAfter(since, editLookback time.Time) ([]Chat, error) {
	request := ChatQueryRequest{
		Limit:  1000,
		Offset: 0,
		With: []ChatQueryWith{
			ChatQueryWithLastMessage,
			ChatQueryWithSMS,
		},
		Sort: QuerySortLastMessage,
	}
	scanWindow := bb.catchUpChatScanWindow
	if scanWindow <= 0 {
		scanWindow = defaultCatchUpChatScanWindow
	}
	// Stop paginating once LastMessage.DateCreated falls past the scan window
	// (generously wider than Apple's edit/unsend windows and editLookback) so
	// reconnect catch-up avoids scanning full historical chat archives while
	// still discovering quiet chats whose pre-window LastMessage was recently
	// edited or retracted.
	stopBefore := since.Add(-scanWindow)
	// Defensive guard in case catchUpChatScanWindow is configured shorter than editLookback.
	if editLookback.Before(stopBefore) {
		stopBefore = editLookback
	}
	chats, err := bb.queryChatsWithStop(request, []Chat{}, stopBefore.UnixMilli())
	if err != nil {
		return nil, err
	}
	sinceMs := since.UnixMilli()
	lookbackMs := editLookback.UnixMilli()
	active := make([]Chat, 0)
	for _, chat := range chats {
		if chat.LastMessage == nil {
			continue
		}
		lm := chat.LastMessage
		if lm.DateCreated >= lookbackMs || lm.DateEdited >= sinceMs || lm.DateRetracted >= sinceMs {
			active = append(active, chat)
		}
	}
	return active, nil
}

func (bb *blueBubbles) runReconnectCatchUp(since time.Time) {
	bb.catchUpMu.Lock()
	defer bb.catchUpMu.Unlock()

	if bb.context().Err() != nil {
		return
	}

	editLookback := since.Add(-defaultEditRetractLookback)
	bb.log.Info().Time("since", since).Time("editLookback", editLookback).Msg("Starting reconnect catch-up sync")
	chats, err := bb.getChatsWithActivityAfter(since, editLookback)
	if err != nil {
		bb.log.Warn().Err(err).Time("since", since).Msg("Reconnect catch-up sync failed to query active chats")
		bb.healthMu.Lock()
		bb.lastCatchUpAt = time.Now()
		bb.lastCatchUpChats = 0
		bb.lastCatchUpMsgs = 0
		bb.lastCatchUpErr = err.Error()
		bb.healthMu.Unlock()
		return
	}

	totalEnqueued := 0
	var firstErr error
	for _, chat := range chats {
		if bb.context().Err() != nil {
			return
		}
		enqueued, chatErr := bb.catchUpChat(chat, since, editLookback)
		if chatErr != nil {
			bb.log.Warn().Err(chatErr).Str("chatGUID", chat.GUID).Msg("Reconnect catch-up sync failed for chat")
			if firstErr == nil {
				firstErr = chatErr
			}
			continue
		}
		totalEnqueued += enqueued
	}

	bb.healthMu.Lock()
	bb.lastCatchUpAt = time.Now()
	bb.lastCatchUpChats = len(chats)
	bb.lastCatchUpMsgs = totalEnqueued
	if firstErr != nil {
		bb.lastCatchUpErr = firstErr.Error()
	} else {
		bb.lastCatchUpErr = ""
	}
	bb.healthMu.Unlock()

	bb.log.Info().Int("chats", len(chats)).Int("messages", totalEnqueued).Time("since", since).Msg("Finished reconnect catch-up sync")
}

func (bb *blueBubbles) catchUpChat(chat Chat, since, editLookback time.Time) (int, error) {
	chatID := chat.GUID
	sinceMs := since.UnixMilli()
	after := editLookback.UnixMilli()
	request := MessageQueryRequest{
		ChatGUID: chatID,
		Limit:    100,
		Offset:   0,
		With:     defaultMessageQueryWith(),
		After:    &after,
		Sort:     MessageQuerySortDesc,
	}

	rawMessages, err := bb.queryChatMessages(request, []Message{}, true)
	if err != nil {
		return 0, err
	}

	// Build chronological candidate list (oldest -> newest) so replies and tapbacks
	// follow their target messages. Also include a pre-lookback LastMessage if it was
	// edited or retracted during the disconnect window.
	candidates := make([]Message, 0, len(rawMessages)+1)
	seenCandidateGUIDs := make(map[string]struct{}, len(rawMessages)+1)
	if chat.LastMessage != nil && chat.LastMessage.GUID != "" &&
		(chat.LastMessage.DateRetracted >= sinceMs || chat.LastMessage.DateEdited >= sinceMs) {
		inRaw := false
		for _, r := range rawMessages {
			if r.GUID == chat.LastMessage.GUID {
				inRaw = true
				break
			}
		}
		if !inRaw {
			lm := *chat.LastMessage
			if full, fetchErr := bb.getMessageWithDetails(chat.LastMessage.GUID); fetchErr == nil && full != nil && full.GUID != "" {
				lm = *full
			}
			if len(lm.Chats) == 0 {
				lm.Chats = []Chat{{GUID: chatID, GroupID: chat.GroupID}}
			}
			candidates = append(candidates, lm)
			seenCandidateGUIDs[lm.GUID] = struct{}{}
		}
	}
	for i := len(rawMessages) - 1; i >= 0; i-- {
		raw := rawMessages[i]
		if _, dup := seenCandidateGUIDs[raw.GUID]; dup {
			continue
		}
		seenCandidateGUIDs[raw.GUID] = struct{}{}
		candidates = append(candidates, raw)
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	// Build a set of already-bridged message GUIDs so we skip downloading attachments
	// for messages that already arrived before/during the overlap window.
	seenGUIDs := make(map[string]struct{})
	if bb.bridge != nil {
		for _, guid := range bb.bridge.GetMessagesSince(chatID, editLookback.Add(-5*time.Minute)) {
			seenGUIDs[guid] = struct{}{}
		}
	}

	enqueued := 0
	for _, raw := range candidates {
		if bb.context().Err() != nil {
			return enqueued, bb.context().Err()
		}
		if len(raw.Chats) == 0 {
			raw.Chats = []Chat{{GUID: chatID, GroupID: chat.GroupID}}
		}

		_, alreadySeen := seenGUIDs[raw.GUID]
		isRetracted := raw.DateRetracted != 0
		isNewEdit := false
		if raw.DateEdited != 0 {
			if bb.consumePendingEdit(raw.GUID, raw.Text) {
				bb.markEdited(raw.GUID, raw.DateEdited)
			} else if raw.DateEdited >= sinceMs {
				// Inside the explicit reconnect disconnect window: allow recovering unseen
				// edits even when the disconnect lasted longer than editKVTTL.
				isNewEdit = bb.isUnseenEdit(raw.GUID, raw.DateEdited)
			} else {
				isNewEdit = bb.isNewEdit(raw.GUID, raw.DateEdited)
			}
		}

		if raw.DateCreated < sinceMs {
			// Pre-window message: only replay if it was retracted or newly edited during the disconnect window.
			retractedInWindow := raw.DateRetracted >= sinceMs
			editedInWindow := raw.DateEdited >= sinceMs && isNewEdit
			if !retractedInWindow && !editedInWindow {
				continue
			}
		} else if alreadySeen && !isRetracted && !isNewEdit {
			continue
		}

		downloadAttachments := !isRetracted && (!alreadySeen || bb.shouldDownloadEditAttachments(countEffectiveAttachments(raw.Attachments)))
		converted, convErr := bb.convertBBMessageToiMessageWithOptions(raw, downloadAttachments)
		if convErr != nil {
			bb.log.Warn().Err(convErr).Str("guid", raw.GUID).Str("chatGUID", chatID).Msg("Failed to convert catch-up message")
			continue
		}

		kind := inflightOpMessage
		var editTS int64
		if isRetracted {
			kind = inflightOpRetraction
		} else if raw.DateEdited != 0 {
			kind = inflightOpEdit
			editTS = raw.DateEdited
		}
		if ok, sendErr := bb.enqueueIncomingMessage(converted, kind, editTS, true); !ok {
			return enqueued, sendErr
		}
		enqueued++
	}

	return enqueued, nil
}
