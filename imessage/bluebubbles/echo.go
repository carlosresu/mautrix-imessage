package bluebubbles

import (
	"sync"
	"time"
)

// echoTTL bounds how long a change made from Matrix waits for its echo.
const echoTTL = 60 * time.Second

// pendingEchoes remembers changes the bridge made through BlueBubbles (edits,
// group renames) so their websocket echoes aren't bridged back to Matrix.
// Comparing against portal state isn't enough: the echo can arrive before the
// HTTP response does. Keys are namespaced by change, e.g. "edit:<guid>".
type pendingEchoes struct {
	mu      sync.Mutex
	entries map[string]pendingEcho
}

type pendingEcho struct {
	value     string
	expiresAt time.Time
}

// expect records that key should soon echo back with value.
func (p *pendingEchoes) expect(key, value string) {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entries == nil {
		p.entries = make(map[string]pendingEcho)
	}
	for k, v := range p.entries {
		if now.After(v.expiresAt) {
			delete(p.entries, k)
		}
	}
	p.entries[key] = pendingEcho{value: value, expiresAt: now.Add(echoTTL)}
}

// forget drops an expected echo, e.g. after the change failed.
func (p *pendingEchoes) forget(key, value string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.entries[key]; ok && e.value == value {
		delete(p.entries, key)
	}
}

// consume reports whether key with value is an expected echo, and if so stops
// expecting it.
func (p *pendingEchoes) consume(key, value string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[key]
	if !ok || e.value != value {
		return false
	}
	delete(p.entries, key)
	return !time.Now().After(e.expiresAt)
}
