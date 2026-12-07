package bluebubbles

import (
	"time"
)

type pendingEdit struct {
	text      string
	expiresAt time.Time
}

type pendingGroupName struct {
	name      string
	expiresAt time.Time
}

func (bb *blueBubbles) setPendingEdit(guid, newText string) {
	if guid == "" {
		return
	}
	now := time.Now()
	bb.editedLock.Lock()
	defer bb.editedLock.Unlock()
	if bb.pendingEdits == nil {
		bb.pendingEdits = make(map[string]pendingEdit)
	}
	for k, v := range bb.pendingEdits {
		if now.After(v.expiresAt) {
			delete(bb.pendingEdits, k)
		}
	}
	bb.pendingEdits[guid] = pendingEdit{
		text:      newText,
		expiresAt: now.Add(defaultPendingEditTTL),
	}
}

func (bb *blueBubbles) clearPendingEdit(guid, text string) {
	if guid == "" {
		return
	}
	bb.editedLock.Lock()
	defer bb.editedLock.Unlock()
	if p, ok := bb.pendingEdits[guid]; ok && p.text == text {
		delete(bb.pendingEdits, guid)
	}
}

func (bb *blueBubbles) consumePendingEdit(guid, text string) bool {
	if guid == "" {
		return false
	}
	now := time.Now()
	bb.editedLock.Lock()
	defer bb.editedLock.Unlock()
	p, ok := bb.pendingEdits[guid]
	if !ok {
		return false
	}
	if now.After(p.expiresAt) {
		delete(bb.pendingEdits, guid)
		return false
	}
	if p.text != text {
		return false
	}
	delete(bb.pendingEdits, guid)
	return true
}

func (bb *blueBubbles) setPendingGroupName(chatID, name string) {
	if chatID == "" {
		return
	}
	now := time.Now()
	bb.editedLock.Lock()
	defer bb.editedLock.Unlock()
	if bb.pendingGroupNames == nil {
		bb.pendingGroupNames = make(map[string]pendingGroupName)
	}
	for k, v := range bb.pendingGroupNames {
		if now.After(v.expiresAt) {
			delete(bb.pendingGroupNames, k)
		}
	}
	bb.pendingGroupNames[chatID] = pendingGroupName{
		name:      name,
		expiresAt: now.Add(defaultPendingGroupActionTTL),
	}
}

func (bb *blueBubbles) clearPendingGroupName(chatID, name string) {
	if chatID == "" {
		return
	}
	bb.editedLock.Lock()
	defer bb.editedLock.Unlock()
	if p, ok := bb.pendingGroupNames[chatID]; ok && p.name == name {
		delete(bb.pendingGroupNames, chatID)
	}
}

func (bb *blueBubbles) consumePendingGroupName(chatID, name string) bool {
	if chatID == "" {
		return false
	}
	now := time.Now()
	bb.editedLock.Lock()
	defer bb.editedLock.Unlock()
	p, ok := bb.pendingGroupNames[chatID]
	if !ok {
		return false
	}
	if now.After(p.expiresAt) {
		delete(bb.pendingGroupNames, chatID)
		return false
	}
	if p.name != name {
		return false
	}
	delete(bb.pendingGroupNames, chatID)
	return true
}
