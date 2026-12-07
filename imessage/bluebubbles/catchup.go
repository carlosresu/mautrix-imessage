package bluebubbles

import (
	"slices"
	"time"
)

func (bb *blueBubbles) computeCatchUpSince(disconnectedAtNano int64, now time.Time) time.Time {
	overlap := bb.catchUpOverlap
	if overlap <= 0 {
		overlap = time.Duration(bb.wsReadTimeout.Load()) + defaultCatchUpExtraMargin
	}
	base := now
	if disconnectedAtNano > 0 {
		base = time.Unix(0, disconnectedAtNano)
	}
	return base.Add(-overlap)
}

func (bb *blueBubbles) getChatsWithActivityAfter(since, editLookback time.Time) ([]Chat, error) {
	// Stop paginating once LastMessage.DateCreated falls past the scan window
	// (generously wider than Apple's edit/unsend windows and editLookback) so
	// reconnect catch-up avoids scanning full historical chat archives while
	// still discovering quiet chats whose pre-window LastMessage was recently
	// edited or retracted.
	stopBefore := since.Add(-bb.catchUpChatScanWindow)
	// Defensive guard in case catchUpChatScanWindow is configured shorter than editLookback.
	if editLookback.Before(stopBefore) {
		stopBefore = editLookback
	}
	chats, err := bb.queryChats(stopBefore.UnixMilli())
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
	rawMessages, err := bb.queryChatMessages(MessageQueryRequest{
		ChatGUID: chatID,
		Limit:    100,
		With:     defaultMessageQueryWith(),
		After:    &after,
		Sort:     MessageQuerySortDesc,
	}, true)
	if err != nil {
		return 0, err
	}
	candidates := bb.catchUpCandidates(chat, rawMessages, sinceMs)
	if len(candidates) == 0 {
		return 0, nil
	}

	// Already-bridged messages from before/during the overlap window are only
	// replayed for edits and retractions, without re-downloading attachments.
	seenGUIDs := make(map[string]struct{})
	for _, guid := range bb.bridge.GetMessagesSince(chatID, editLookback.Add(-5*time.Minute)) {
		seenGUIDs[guid] = struct{}{}
	}

	enqueued := 0
	for _, raw := range candidates {
		if err := bb.context().Err(); err != nil {
			return enqueued, err
		}
		if len(raw.Chats) == 0 {
			raw.Chats = []Chat{{GUID: chatID, GroupID: chat.GroupID}}
		}
		_, alreadySeen := seenGUIDs[raw.GUID]
		isRetracted := raw.DateRetracted != 0
		isNewEdit := bb.isCatchUpEdit(raw, sinceMs)
		if !shouldReplay(raw, sinceMs, alreadySeen, isNewEdit) {
			continue
		}

		downloadAttachments := !isRetracted && (!alreadySeen || bb.shouldDownloadEditAttachments(countEffectiveAttachments(raw.Attachments)))
		converted, convErr := bb.convertBBMessageToiMessageWithOptions(raw, downloadAttachments)
		if convErr != nil {
			bb.log.Warn().Err(convErr).Str("guid", raw.GUID).Str("chatGUID", chatID).Msg("Failed to convert catch-up message")
			continue
		}
		kind, editTS := messageOp(raw)
		if ok, sendErr := bb.enqueueIncomingMessage(converted, kind, editTS, true); !ok {
			return enqueued, sendErr
		}
		enqueued++
	}
	return enqueued, nil
}

// catchUpCandidates orders rawMessages (newest first) oldest first, so replies
// and tapbacks follow their targets. It prepends the chat's last message if
// that predates the query but was edited or retracted during the disconnect.
func (bb *blueBubbles) catchUpCandidates(chat Chat, rawMessages []Message, sinceMs int64) []Message {
	candidates := make([]Message, 0, len(rawMessages)+1)
	seen := make(map[string]struct{}, len(rawMessages)+1)
	lm := chat.LastMessage
	if lm != nil && lm.GUID != "" && (lm.DateRetracted >= sinceMs || lm.DateEdited >= sinceMs) &&
		!slices.ContainsFunc(rawMessages, func(r Message) bool { return r.GUID == lm.GUID }) {
		last := *lm
		if full, err := bb.getMessage(lm.GUID, messageDetails); err == nil && full.GUID != "" {
			last = *full
		}
		if len(last.Chats) == 0 {
			last.Chats = []Chat{{GUID: chat.GUID, GroupID: chat.GroupID}}
		}
		candidates = append(candidates, last)
		seen[last.GUID] = struct{}{}
	}
	for i := len(rawMessages) - 1; i >= 0; i-- {
		raw := rawMessages[i]
		if _, dup := seen[raw.GUID]; dup {
			continue
		}
		seen[raw.GUID] = struct{}{}
		candidates = append(candidates, raw)
	}
	return candidates
}

// isCatchUpEdit reports whether raw carries an edit Matrix hasn't seen yet.
func (bb *blueBubbles) isCatchUpEdit(raw Message, sinceMs int64) bool {
	switch {
	case raw.DateEdited == 0:
		return false
	case bb.echoes.consume("edit:"+raw.GUID, raw.Text):
		bb.markEdited(raw.GUID, raw.DateEdited)
		return false
	case isEmptyEditedMessage(raw) && bb.echoes.consume("unsend:"+raw.GUID, ""):
		bb.markEdited(raw.GUID, raw.DateEdited)
		return false
	case raw.DateEdited >= sinceMs:
		// Inside the explicit reconnect disconnect window: allow recovering unseen
		// edits even when the disconnect lasted longer than editKVTTL.
		return bb.isUnseenEdit(raw.GUID, raw.DateEdited)
	}
	return bb.isNewEdit(raw.GUID, raw.DateEdited)
}

// shouldReplay reports whether catch-up should bridge raw. A message created
// before the disconnect window is replayed only if it was retracted or newly
// edited during it; a newer one unless it was already bridged unchanged (or is
// an empty-edit unsend that was already handled).
func shouldReplay(raw Message, sinceMs int64, alreadySeen, isNewEdit bool) bool {
	if raw.DateCreated < sinceMs {
		return raw.DateRetracted >= sinceMs || (raw.DateEdited >= sinceMs && isNewEdit)
	}
	if raw.DateRetracted != 0 || isNewEdit {
		return true
	}
	if isEmptyEditedMessage(raw) {
		return false
	}
	return !alreadySeen
}
