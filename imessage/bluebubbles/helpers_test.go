package bluebubbles

import (
	"encoding/json"
	"testing"
	"sync"
	"time"

	"go.mau.fi/mautrix-imessage/imessage"
)

// eventDemux splits the connector's single event stream back into one channel
// per event type so tests can wait for a specific kind of event.
type eventDemux struct {
	mu       sync.Mutex
	messages chan *imessage.Message
	receipts chan *imessage.ReadReceipt
	statuses chan *imessage.SendMessageStatus
	chats    chan *imessage.ChatInfo
	typing   chan *imessage.TypingNotification
}

var demuxes sync.Map

// demux moves every event already queued on bb.events to the typed channels
// before returning, so non-blocking reads see them, and keeps forwarding later
// events in the background.
func (bb *blueBubbles) demux() *eventDemux {
	d := &eventDemux{
		messages: make(chan *imessage.Message, 256),
		receipts: make(chan *imessage.ReadReceipt, 256),
		statuses: make(chan *imessage.SendMessageStatus, 256),
		chats:    make(chan *imessage.ChatInfo, 256),
		typing:   make(chan *imessage.TypingNotification, 256),
	}
	actual, loaded := demuxes.LoadOrStore(bb, d)
	d = actual.(*eventDemux)
	if !loaded {
		go func() {
			for {
				d.drain(bb)
				time.Sleep(time.Millisecond)
			}
		}()
	}
	d.drain(bb)
	return d
}

func (d *eventDemux) drain(bb *blueBubbles) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for {
		select {
		case evt := <-bb.events:
			switch evt := evt.(type) {
			case *imessage.Message:
				d.messages <- evt
			case *imessage.ReadReceipt:
				d.receipts <- evt
			case *imessage.SendMessageStatus:
				d.statuses <- evt
			case *imessage.ChatInfo:
				d.chats <- evt
			case *imessage.TypingNotification:
				d.typing <- evt
			}
		default:
			return
		}
	}
}

func (bb *blueBubbles) MessageChan() <-chan *imessage.Message         { return bb.demux().messages }
func (bb *blueBubbles) ReadReceiptChan() <-chan *imessage.ReadReceipt { return bb.demux().receipts }
func (bb *blueBubbles) MessageStatusChan() <-chan *imessage.SendMessageStatus {
	return bb.demux().statuses
}
func (bb *blueBubbles) ChatChan() <-chan *imessage.ChatInfo { return bb.demux().chats }
func (bb *blueBubbles) TypingNotificationChan() <-chan *imessage.TypingNotification {
	return bb.demux().typing
}

func NewBlueBubblesConnector(b imessage.Bridge) (imessage.API, error) { return New(b), nil }

func (bb *blueBubbles) SendMessageBridgeResult(_, messageID string, _ string, success bool) {
	bb.completeInflightOp(messageID, 0, inflightOpMessage, 0, success)
}

// jsonPayload round-trips v through JSON, as BlueBubbles payloadData arrives.
func jsonPayload(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
