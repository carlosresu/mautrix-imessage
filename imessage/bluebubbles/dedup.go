package bluebubbles

import (
	"sort"
	"strconv"
	"time"

	"go.mau.fi/mautrix-imessage/imessage"
)

type inflightMessageOpKind uint8

const (
	inflightOpMessage inflightMessageOpKind = iota
	inflightOpEdit
	inflightOpRetraction
)

type retractionTombstone struct {
	opID        uint64
	completedAt time.Time
}

type inflightMessageOp struct {
	id         uint64
	kind       inflightMessageOpKind
	dateEdited int64
	enqueuedAt time.Time
}

func (bb *blueBubbles) pruneExpiredEditTimestamps(now time.Time) {
	ttl := bb.editKVTTL
	if ttl <= 0 {
		ttl = defaultEditKVTTL
	}
	cutoffMs := now.Add(-ttl).UnixMilli()

	bb.editedLock.Lock()
	for guid, ts := range bb.lastEdited {
		if ts < cutoffMs {
			delete(bb.lastEdited, guid)
		}
	}
	bb.editedLock.Unlock()

	kv := bb.bridge
	deleted, err := kv.DeleteKVPrefixOlderThan(kvEditedPrefix, cutoffMs)
	if err != nil {
		bb.log.Warn().Err(err).Int64("cutoffMs", cutoffMs).Msg("Failed to prune expired persisted BlueBubbles edit timestamps")
		return
	}
	if deleted > 0 {
		bb.log.Debug().Int64("deleted", deleted).Int64("cutoffMs", cutoffMs).Msg("Pruned expired persisted BlueBubbles edit timestamps")
	}
}

func (bb *blueBubbles) editKVCleanupLoop() {
	if bb.context().Err() != nil {
		return
	}
	bb.pruneExpiredEditTimestamps(time.Now())

	interval := bb.editKVCleanupInterval
	if interval <= 0 {
		interval = defaultEditKVCleanupInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-bb.context().Done():
			return
		case now := <-ticker.C:
			bb.pruneExpiredEditTimestamps(now)
		}
	}
}

func (bb *blueBubbles) getPersistedEditTS(guid string) int64 {
	kv := bb.bridge
	raw := kv.GetKV(kvEditedPrefix + guid)
	if raw == "" {
		return 0
	}
	ts, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return ts
}

func (bb *blueBubbles) persistEditTS(guid string, dateEdited int64) {
	kv := bb.bridge
	kv.SetKV(kvEditedPrefix+guid, strconv.FormatInt(dateEdited, 10))
}

func (bb *blueBubbles) deletePersistedEditTS(guid string) {
	kv := bb.bridge
	kv.DeleteKV(kvEditedPrefix + guid)
}

func (bb *blueBubbles) shouldDownloadEditAttachments(attachmentCount int) bool {
	if attachmentCount == 0 || attachmentCount > 1 {
		return false
	}
	if !bb.bridge.IsCaptionInMessage() {
		return false
	}
	return true
}

func (bb *blueBubbles) isNewEdit(guid string, dateEdited int64) bool {
	if guid == "" || dateEdited == 0 {
		return false
	}
	// Ignore edits older than the persisted edit KV TTL on unsolicited updates so
	// read/delivery updates on historical edited messages whose bb_edit: row was
	// pruned do not re-bridge duplicate edits to Matrix.
	ttl := bb.editKVTTL
	if ttl <= 0 {
		ttl = defaultEditKVTTL
	}
	if dateEdited < time.Now().Add(-ttl).UnixMilli() {
		return false
	}
	return bb.isUnseenEdit(guid, dateEdited)
}

func (bb *blueBubbles) getInflightOpTTL() time.Duration {
	if bb.inflightOpTTL > 0 {
		return bb.inflightOpTTL
	}
	return defaultInflightOpTTL
}

func (bb *blueBubbles) getInflightOpCap() int {
	if bb.inflightOpCap > 0 {
		return bb.inflightOpCap
	}
	return maxTrackedInflightOps
}

func (bb *blueBubbles) pruneInflightGUIDLocked(guid string, cutoff time.Time) {
	queue := bb.inflightOps[guid]
	if len(queue) == 0 {
		return
	}
	kept := queue[:0]
	for _, op := range queue {
		if !op.enqueuedAt.IsZero() && op.enqueuedAt.Before(cutoff) {
			continue
		}
		kept = append(kept, op)
	}
	for i := len(kept); i < len(queue); i++ {
		queue[i] = inflightMessageOp{}
	}
	if len(kept) == 0 {
		delete(bb.inflightOps, guid)
	} else {
		bb.inflightOps[guid] = kept
	}
}

func (bb *blueBubbles) enforceInflightCapLocked(now time.Time) {
	capLimit := bb.getInflightOpCap()
	if len(bb.inflightOps) < capLimit {
		return
	}
	cutoff := now.Add(-bb.getInflightOpTTL())
	for guid := range bb.inflightOps {
		bb.pruneInflightGUIDLocked(guid, cutoff)
	}
	if len(bb.inflightOps) < capLimit {
		return
	}
	// Evict a batch (~10%, minimum 1) in a single pass so sustained pressure at
	// capacity amortizes to O(1) per insert instead of scanning on every message.
	// Prefer oldest plain-message-only GUIDs before touching live edit/retraction ops.
	evictBatch := capLimit / 10
	if evictBatch < 1 {
		evictBatch = 1
	}
	targetLen := capLimit - evictBatch
	if targetLen < 0 {
		targetLen = 0
	}
	toEvict := len(bb.inflightOps) - targetLen
	if toEvict <= 0 {
		return
	}

	type inflightEvictCandidate struct {
		guid      string
		oldestID  uint64
		plainOnly bool
	}
	candidates := make([]inflightEvictCandidate, 0, len(bb.inflightOps))
	for guid, queue := range bb.inflightOps {
		if len(queue) == 0 {
			delete(bb.inflightOps, guid)
			continue
		}
		plainOnly := true
		for _, op := range queue {
			if op.kind != inflightOpMessage {
				plainOnly = false
				break
			}
		}
		candidates = append(candidates, inflightEvictCandidate{
			guid:      guid,
			oldestID:  queue[0].id,
			plainOnly: plainOnly,
		})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].plainOnly != candidates[j].plainOnly {
			return candidates[i].plainOnly
		}
		return candidates[i].oldestID < candidates[j].oldestID
	})
	if toEvict > len(candidates) {
		toEvict = len(candidates)
	}
	for i := 0; i < toEvict; i++ {
		delete(bb.inflightOps, candidates[i].guid)
	}
}

func (bb *blueBubbles) getRetractionTombstoneTTL() time.Duration {
	if bb.retractionTombstoneTTL > 0 {
		return bb.retractionTombstoneTTL
	}
	return defaultRetractionTombstoneTTL
}

// recordRetractionTombstoneLocked remembers that retraction opID for guid has
// completed successfully. Must be called with editedLock held.
func (bb *blueBubbles) recordRetractionTombstoneLocked(guid string, opID uint64, now time.Time) {
	if guid == "" || opID == 0 {
		return
	}
	if bb.retractedOps == nil {
		bb.retractedOps = make(map[string]retractionTombstone)
	}
	if prev, ok := bb.retractedOps[guid]; ok && prev.opID >= opID {
		bb.retractedOps[guid] = retractionTombstone{opID: prev.opID, completedAt: now}
		return
	}
	if _, exists := bb.retractedOps[guid]; !exists {
		capLimit := bb.getInflightOpCap()
		if len(bb.retractedOps) >= capLimit {
			cutoff := now.Add(-bb.getRetractionTombstoneTTL())
			for k, tomb := range bb.retractedOps {
				if tomb.completedAt.Before(cutoff) {
					delete(bb.retractedOps, k)
				}
			}
		}
		for len(bb.retractedOps) >= capLimit {
			var oldestGUID string
			var oldest time.Time
			for k, tomb := range bb.retractedOps {
				if oldestGUID == "" || tomb.completedAt.Before(oldest) {
					oldestGUID, oldest = k, tomb.completedAt
				}
			}
			delete(bb.retractedOps, oldestGUID)
		}
	}
	bb.retractedOps[guid] = retractionTombstone{opID: opID, completedAt: now}
}

// supersededByRetractionLocked reports whether an op with opID for guid is
// older than a retraction that already completed successfully. Must be called
// with editedLock held.
func (bb *blueBubbles) supersededByRetractionLocked(guid string, opID uint64, now time.Time) bool {
	if opID == 0 {
		return false
	}
	tomb, ok := bb.retractedOps[guid]
	if !ok {
		return false
	}
	if tomb.completedAt.Before(now.Add(-bb.getRetractionTombstoneTTL())) {
		delete(bb.retractedOps, guid)
		return false
	}
	return opID < tomb.opID
}

func (bb *blueBubbles) isUnseenEdit(guid string, dateEdited int64) bool {
	if guid == "" || dateEdited == 0 {
		return false
	}
	bb.editedLock.Lock()
	bb.pruneInflightGUIDLocked(guid, time.Now().Add(-bb.getInflightOpTTL()))
	if queue := bb.inflightOps[guid]; len(queue) > 0 {
		var maxInflight int64
		for _, op := range queue {
			if op.kind == inflightOpEdit && op.dateEdited > maxInflight {
				maxInflight = op.dateEdited
			}
		}
		if maxInflight > 0 && dateEdited <= maxInflight {
			bb.editedLock.Unlock()
			return false
		}
	}
	if prev, ok := bb.lastEdited[guid]; ok {
		bb.editedLock.Unlock()
		return dateEdited > prev
	}
	bb.editedLock.Unlock()

	if persisted := bb.getPersistedEditTS(guid); persisted > 0 {
		bb.editedLock.Lock()
		if bb.lastEdited == nil {
			bb.lastEdited = make(map[string]int64)
		}
		if prev, ok := bb.lastEdited[guid]; !ok || persisted > prev {
			if len(bb.lastEdited) >= maxTrackedEditedMessages {
				bb.lastEdited = make(map[string]int64)
			}
			bb.lastEdited[guid] = persisted
		}
		bb.editedLock.Unlock()
		return dateEdited > persisted
	}
	return true
}

func (bb *blueBubbles) registerInflightOp(guid string, kind inflightMessageOpKind, dateEdited int64) uint64 {
	if guid == "" {
		return 0
	}
	now := time.Now()
	bb.editedLock.Lock()
	if bb.inflightOps == nil {
		bb.inflightOps = make(map[string][]inflightMessageOp)
	}
	bb.pruneInflightGUIDLocked(guid, now.Add(-bb.getInflightOpTTL()))
	if _, exists := bb.inflightOps[guid]; !exists {
		bb.enforceInflightCapLocked(now)
	}
	bb.nextInflightOpID++
	opID := bb.nextInflightOpID
	bb.inflightOps[guid] = append(bb.inflightOps[guid], inflightMessageOp{
		id:         opID,
		kind:       kind,
		dateEdited: dateEdited,
		enqueuedAt: now,
	})
	bb.editedLock.Unlock()
	return opID
}

func (bb *blueBubbles) cancelInflightOp(guid string, opID uint64) {
	if guid == "" || opID == 0 {
		return
	}
	bb.editedLock.Lock()
	defer bb.editedLock.Unlock()
	queue := bb.inflightOps[guid]
	for i, op := range queue {
		if op.id == opID {
			if len(queue) == 1 {
				delete(bb.inflightOps, guid)
			} else {
				copy(queue[i:], queue[i+1:])
				queue[len(queue)-1] = inflightMessageOp{}
				bb.inflightOps[guid] = queue[:len(queue)-1]
			}
			return
		}
	}
}

func (bb *blueBubbles) enqueueIncomingMessage(msg *imessage.Message, kind inflightMessageOpKind, dateEdited int64, blockUntilCtx bool) (bool, error) {
	opID := bb.registerInflightOp(msg.GUID, kind, dateEdited)
	msg.BridgeOperationID = opID
	if kind == inflightOpEdit {
		msg.BridgeEditTimestamp = dateEdited
	} else {
		msg.BridgeEditTimestamp = 0
	}
	if blockUntilCtx {
		select {
		case bb.events <- msg:
			return true, nil
		case <-bb.context().Done():
			bb.cancelInflightOp(msg.GUID, opID)
			msg.CleanupTempAttachments()
			return false, bb.context().Err()
		}
	}
	select {
	case bb.events <- msg:
		return true, nil
	default:
		bb.cancelInflightOp(msg.GUID, opID)
		msg.CleanupTempAttachments()
		return false, nil
	}
}

func (bb *blueBubbles) markEditedLocked(guid string, dateEdited int64) bool {
	if guid == "" || dateEdited == 0 {
		return false
	}
	if bb.lastEdited == nil {
		bb.lastEdited = make(map[string]int64)
	}
	if prev, ok := bb.lastEdited[guid]; ok && dateEdited <= prev {
		return false
	}
	if len(bb.lastEdited) >= maxTrackedEditedMessages {
		bb.lastEdited = make(map[string]int64)
	}
	bb.lastEdited[guid] = dateEdited
	return true
}

func (bb *blueBubbles) markEdited(guid string, dateEdited int64) {
	if guid == "" || dateEdited == 0 {
		return
	}
	bb.editedLock.Lock()
	updated := bb.markEditedLocked(guid, dateEdited)
	bb.editedLock.Unlock()

	if updated {
		bb.persistEditTS(guid, dateEdited)
	}
}

func (bb *blueBubbles) completeInflightOp(messageID string, opID uint64, fallbackKind inflightMessageOpKind, fallbackEditTS int64, success bool) {
	if messageID == "" {
		return
	}
	bb.editedLock.Lock()
	bb.pruneInflightGUIDLocked(messageID, time.Now().Add(-bb.getInflightOpTTL()))
	queue := bb.inflightOps[messageID]
	idx := -1
	if opID != 0 {
		for i, candidate := range queue {
			if candidate.id == opID {
				idx = i
				break
			}
		}
	} else if len(queue) > 0 {
		idx = 0
	}

	var op inflightMessageOp
	if idx >= 0 {
		op = queue[idx]
		if len(queue) == 1 {
			delete(bb.inflightOps, messageID)
		} else {
			copy(queue[idx:], queue[idx+1:])
			queue[len(queue)-1] = inflightMessageOp{}
			queue = queue[:len(queue)-1]
			if success && op.kind == inflightOpRetraction {
				for i := range queue {
					if queue[i].id < op.id && queue[i].kind == inflightOpEdit {
						queue[i].kind = inflightOpMessage
						queue[i].dateEdited = 0
					}
				}
			}
			bb.inflightOps[messageID] = queue
		}
	} else if opID != 0 && success && fallbackKind != inflightOpMessage {
		// Exact operation acknowledgment arrived after the tracking entry expired
		// or was evicted under cap pressure; honor the operation metadata carried
		// on the queued delivery itself.
		op = inflightMessageOp{
			id:         opID,
			kind:       fallbackKind,
			dateEdited: fallbackEditTS,
		}
		if op.kind == inflightOpRetraction && len(queue) > 0 {
			for i := range queue {
				if queue[i].id < op.id && queue[i].kind == inflightOpEdit {
					queue[i].kind = inflightOpMessage
					queue[i].dateEdited = 0
				}
			}
			bb.inflightOps[messageID] = queue
		}
	} else {
		bb.editedLock.Unlock()
		return
	}
	var persistEditTS int64
	if success {
		now := time.Now()
		switch op.kind {
		case inflightOpMessage:
		case inflightOpRetraction:
			delete(bb.lastEdited, messageID)
			bb.recordRetractionTombstoneLocked(messageID, op.id, now)
		case inflightOpEdit:
			if bb.supersededByRetractionLocked(messageID, op.id, now) {
				// A newer retraction already completed (this edit's tracking
				// entry was evicted before the retraction scrubbed it): don't
				// re-mark the retracted message as edited.
				bb.editedLock.Unlock()
				return
			}
			if bb.markEditedLocked(messageID, op.dateEdited) {
				persistEditTS = op.dateEdited
			}
		}
	}
	bb.editedLock.Unlock()

	if !success {
		return
	}
	switch op.kind {
	case inflightOpMessage:
	case inflightOpRetraction:
		bb.deletePersistedEditTS(messageID)
	case inflightOpEdit:
		if persistEditTS != 0 {
			bb.persistEditTS(messageID, persistEditTS)
		}
	}
}

func (bb *blueBubbles) MessageBridged(msg *imessage.Message, success bool) {
	if msg == nil || msg.GUID == "" {
		return
	}
	fallbackKind := inflightOpMessage
	var fallbackEditTS int64
	if msg.IsRetracted {
		fallbackKind = inflightOpRetraction
	} else if msg.BridgeEditTimestamp > 0 {
		fallbackKind = inflightOpEdit
		fallbackEditTS = msg.BridgeEditTimestamp
	}
	bb.completeInflightOp(msg.GUID, msg.BridgeOperationID, fallbackKind, fallbackEditTS, success)
}
