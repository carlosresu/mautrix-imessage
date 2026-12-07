package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridge/commands"

	"go.mau.fi/mautrix-imessage/imessage"
)

func TestFormatHealthReport(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 24, 18, 0, 0, 0, time.UTC)
	helperTrue := true
	helperFalse := false

	healthy := formatHealthReport(imessage.ConnectorHealth{
		ServerVersion:    "1.9.7",
		OSVersion:        "15.3.1",
		PrivateAPI:       true,
		HelperConnected:  &helperTrue,
		WSConnected:      true,
		ConnectedSince:   now.Add(-2 * time.Hour),
		LastEventAt:      now.Add(-45 * time.Second),
		ReconnectCount:   1,
		LastCatchUpAt:    now.Add(-2 * time.Hour),
		LastCatchUpChats: 3,
		LastCatchUpMsgs:  7,
	}, now)
	for _, want := range []string{"Healthy", "1.9.7", "macOS 15.3.1", "helper: connected", "connected for 2h", "45s ago", "3 chats, 7 messages"} {
		if !strings.Contains(healthy, want) {
			t.Fatalf("expected healthy report to contain %q, got:\n%s", want, healthy)
		}
	}

	degradedHelper := formatHealthReport(imessage.ConnectorHealth{
		ServerVersion:   "1.9.7",
		PrivateAPI:      true,
		HelperConnected: &helperFalse,
		WSConnected:     true,
	}, now)
	if !strings.Contains(degradedHelper, "Degraded (Private API helper disconnected") || !strings.Contains(degradedHelper, "DISCONNECTED") {
		t.Fatalf("expected degraded helper report, got:\n%s", degradedHelper)
	}

	disconnected := formatHealthReport(imessage.ConnectorHealth{
		WSConnected:       false,
		DisconnectedSince: now.Add(-30 * time.Second),
		LastDisconnectErr: "unexpected EOF",
		ServerInfoErr:     "connection refused",
	}, now)
	if !strings.Contains(disconnected, "Disconnected") || !strings.Contains(disconnected, "unexpected EOF") || !strings.Contains(disconnected, "connection refused") {
		t.Fatalf("expected disconnected report details, got:\n%s", disconnected)
	}

	// Never connected and server unreachable: no overflowing durations, no
	// empty server line, and no trailing whitespace.
	neverConnected := formatHealthReport(imessage.ConnectorHealth{ServerInfoErr: "connection refused"}, now)
	for _, bad := range []string{"2562047h", "**Server:**", " \n"} {
		if strings.Contains(neverConnected+"\n", bad) {
			t.Fatalf("never-connected report contains %q:\n%s", bad, neverConnected)
		}
	}
	if !strings.Contains(neverConnected, "- **WebSocket:** disconnected, reconnects: 0") || !strings.Contains(neverConnected, "none yet") {
		t.Fatalf("unexpected never-connected report:\n%s", neverConnected)
	}
	withCatchUpErr := formatHealthReport(imessage.ConnectorHealth{WSConnected: true, LastCatchUpAt: now.Add(-time.Minute), LastCatchUpErr: "timeout"}, now)
	if !strings.Contains(withCatchUpErr, "(0 chats, 0 messages) — error: `timeout`") {
		t.Fatalf("expected catch-up error suffix, got:\n%s", withCatchUpErr)
	}
}

func TestHealthCommandKeepsStatusAlias(t *testing.T) {
	t.Parallel()
	for _, h := range bridgeCommands() {
		if h.GetName() == "health" {
			if aliased, ok := h.(commands.AliasedHandler); !ok || !slices.Contains(aliased.GetAliases(), "status") {
				t.Fatal("expected health command to keep its status alias")
			}
			return
		}
	}
	t.Fatal("health command not registered")
}
