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

// mustRecvMessage returns the next message, failing the test after 10s or if
// it isn't a T.
func mustRecvMessage[T imessage.Message](t *testing.T, bb *blueBubbles) T {
	t.Helper()
	evt := mustRecvEvent[imessage.MessageEvent](t, bb)
	msg, ok := evt.Message.(T)
	if !ok {
		t.Fatalf("got %T %s, want %T", evt.Message, evt.Message.Header().GUID, msg)
	}
	return msg
}

// recvMessage returns the next message within wait (or already queued with a
// nil wait), if any.
func recvMessage(bb *blueBubbles, wait <-chan time.Time) (imessage.Message, bool) {
	evt, ok := recvEvent[imessage.MessageEvent](bb, wait)
	return evt.Message, ok
}

// convert converts raw as a new message, failing the test on error.
func convert[T imessage.Message](t *testing.T, bb *blueBubbles, raw Message) T {
	t.Helper()
	msg, err := bb.convertMessage(raw, asNew)
	if err != nil {
		t.Fatalf("convertMessage(%s): %v", raw.GUID, err)
	}
	out, ok := msg.(T)
	if !ok {
		t.Fatalf("convertMessage(%s) = %T, want %T", raw.GUID, msg, out)
	}
	return out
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

// localPath returns the temp file of a downloaded attachment.
func localPath(t *testing.T, att imessage.Attachment) string {
	t.Helper()
	file, ok := att.(*imessage.LocalFile)
	if !ok {
		t.Fatalf("attachment %+v wasn't downloaded", att)
	}
	return file.Path
}
