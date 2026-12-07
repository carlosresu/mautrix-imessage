// mautrix-imessage - A Matrix-iMessage puppeting bridge.
// Copyright (C) 2022 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package imessage

import (
	"errors"
	"os"
	"strconv"
	"time"

	"github.com/gabriel-vasile/mimetype"
	log "maunium.net/go/maulogger/v2"
)

// Message is a sealed union of the message kinds BlueBubbles produces. Each
// kind carries only the fields that are valid for it.
//
//sumtype:decl
type Message interface {
	isMessage()
	Header() *MessageHeader
}

// MessageHeader holds the fields every message kind has.
type MessageHeader struct {
	GUID     string
	ChatGUID string
	// ThreadID is the group's persistent ID (BlueBubbles Chats[0].GroupID).
	// It re-IDs a group portal whose chat GUID changed.
	ThreadID string
	// Sender is empty for messages from the bridge user.
	Sender   Identifier
	IsFromMe bool
	IsRead   bool
	Service  string
	Time     time.Time
}

func (h *MessageHeader) Header() *MessageHeader { return h }

// SenderText names the sender for logs.
func (h *MessageHeader) SenderText() string {
	if h.IsFromMe {
		return "self"
	}
	return h.Sender.LocalID
}

// PartRef points at one part of a message.
type PartRef struct {
	GUID string
	Part int
}

// MessageContent is the text and attachments of a Text or Edit.
type MessageContent struct {
	Body        string
	Subject     string
	Attachments []Attachment
	RichLink    *RichLink
}

// Text is a message with text and/or attachments.
type Text struct {
	MessageHeader
	MessageContent
	IsAudioMessage bool
	ReplyTo        *PartRef
	// EditedAt is when the message was last edited (Unix ms), or 0. A message
	// seen for the first time after being edited arrives as Text, not Edit.
	EditedAt int64
}

// Edit replaces the content of an already bridged message. Its Attachments
// locate the caption part: only a single attachment that caption_in_message
// merges with the caption is downloaded, the rest are AttachmentStubs.
type Edit struct {
	MessageHeader
	MessageContent
	// EditedAt is when the message was edited (Unix ms). The portal bridges an
	// edit only if it is newer than the last one it bridged.
	EditedAt int64
}

// Unsend retracts every part of a message.
type Unsend struct{ MessageHeader }

// Tapback adds or removes a reaction.
type Tapback struct {
	MessageHeader
	Target PartRef
	// Type is never offset by TapbackRemoveOffset; Remove says it's a removal.
	Type        TapbackType
	CustomEmoji string
	Remove      bool
}

// Rename changes a group's name.
type Rename struct {
	MessageHeader
	NewName string
}

type MemberAction int

const (
	MemberAdded MemberAction = iota
	MemberRemoved
)

// MemberChange adds or removes a group member.
type MemberChange struct {
	MessageHeader
	Member Identifier
	Action MemberAction
}

// AvatarChange sets a group's avatar. Avatar is nil when it was removed.
type AvatarChange struct {
	MessageHeader
	Avatar Attachment
}

func (*Text) isMessage()         {}
func (*Edit) isMessage()         {}
func (*Unsend) isMessage()       {}
func (*Tapback) isMessage()      {}
func (*Rename) isMessage()       {}
func (*MemberChange) isMessage() {}
func (*AvatarChange) isMessage() {}

// Emoji is the Matrix reaction key of the tapback.
func (tb *Tapback) Emoji() string {
	if tb.Type == TapbackCustomEmoji && tb.CustomEmoji != "" {
		return tb.CustomEmoji
	}
	return tb.Type.Emoji()
}

// Attachment is a sealed union of the states a message attachment can be in.
//
//sumtype:decl
type Attachment interface {
	isAttachment()
	Name() string
}

// LocalFile is a downloaded attachment. Path is a temp file that whoever
// handles the message deletes.
type LocalFile struct {
	Path     string
	FileName string
	MimeType string
}

// AttachmentStub is an attachment that was listed but not downloaded.
type AttachmentStub struct {
	FileName string
	MimeType string
}

// FailedDownload is an attachment whose download failed.
type FailedDownload struct {
	FileName string
	Err      string
}

func (*LocalFile) isAttachment()      {}
func (*AttachmentStub) isAttachment() {}
func (*FailedDownload) isAttachment() {}

func (f *LocalFile) Name() string      { return f.FileName }
func (s *AttachmentStub) Name() string { return s.FileName }
func (f *FailedDownload) Name() string { return f.FileName }

// DetectMimeType returns MimeType, sniffing it from the file if it's unset.
func (f *LocalFile) DetectMimeType() string {
	if f.MimeType == "" {
		mime, err := mimetype.DetectFile(f.Path)
		if err != nil {
			log.DefaultLogger.Warnfln("Failed to detect mime type from %s: %v", f.Path, err)
			return ""
		}
		f.MimeType = mime.String()
	}
	return f.MimeType
}

func (f *LocalFile) Read() ([]byte, error) {
	return os.ReadFile(f.Path)
}

// Remove deletes the temp file, ignoring one that's already gone.
func (f *LocalFile) Remove() {
	if err := os.Remove(f.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.DefaultLogger.Warnfln("Failed to delete temp attachment %s: %v", f.Path, err)
	}
}

// RemoveTempFiles deletes the downloaded attachments of msg.
func RemoveTempFiles(msg Message) {
	var attachments []Attachment
	switch msg := msg.(type) {
	case *Text:
		attachments = msg.Attachments
	case *Edit:
		attachments = msg.Attachments
	case *AvatarChange:
		attachments = []Attachment{msg.Avatar}
	case *Unsend, *Tapback, *Rename, *MemberChange:
	}
	for _, att := range attachments {
		if file, ok := att.(*LocalFile); ok {
			file.Remove()
		}
	}
}

// LastEditKey is the kv_store key holding the time (Unix ms) of the latest
// edit of message guid that reached Matrix. The portal writes it when it
// bridges an edit; the connector reads it to skip edits that are already
// bridged and writes it for edits made from Matrix.
func LastEditKey(guid string) string {
	return "bb_edit:" + guid
}

// PartialMessageKey is the kv_store key marking a message only some of whose
// parts reached Matrix. The portal writes it; the connector reads it to send
// the whole message again, so the portal can fill in the missing parts.
func PartialMessageKey(guid string) string {
	return "partial_message:" + guid
}

// ParseEditTime parses a LastEditKey value, returning 0 if it's unset or invalid.
func ParseEditTime(raw string) int64 {
	ts, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return ts
}
