package bluebubbles

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"go.mau.fi/mautrix-imessage/imessage"
)

// eventStash holds events a test read from bb.Events() while waiting for an
// event of another type.
type eventStash struct {
	mu     sync.Mutex
	events []imessage.Event
}

var eventStashes sync.Map // *blueBubbles -> *eventStash

// recvEvent returns the next event of type T from bb.Events(). It waits until
// wait fires, or with a nil wait only looks at events already queued. Events of
// other types stay queued, in order, for later calls.
func recvEvent[T imessage.Event](bb *blueBubbles, wait <-chan time.Time) (T, bool) {
	s, _ := eventStashes.LoadOrStore(bb, &eventStash{})
	stash := s.(*eventStash)
	stash.mu.Lock()
	defer stash.mu.Unlock()
	for i, evt := range stash.events {
		if v, ok := evt.(T); ok {
			stash.events = append(stash.events[:i], stash.events[i+1:]...)
			return v, true
		}
	}
	var zero T
	for {
		var evt imessage.Event
		if wait == nil {
			select {
			case evt = <-bb.events:
			default:
				return zero, false
			}
		} else {
			select {
			case evt = <-bb.events:
			case <-wait:
				return zero, false
			}
		}
		if v, ok := evt.(T); ok {
			return v, true
		}
		stash.events = append(stash.events, evt)
	}
}

// mustRecvEvent returns the next event of type T, failing the test after 10s.
func mustRecvEvent[T imessage.Event](t *testing.T, bb *blueBubbles) T {
	t.Helper()
	v, ok := recvEvent[T](bb, time.After(10*time.Second))
	if !ok {
		t.Fatalf("timed out waiting for %T", v)
	}
	return v
}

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
