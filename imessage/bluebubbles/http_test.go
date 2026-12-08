package bluebubbles

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// serveBodies points every HTTP client at a fake server that answers each
// path with the given body (HTTP 200).
func serveBodies(bb *blueBubbles, bodies map[string]string) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(bodies[req.URL.Path])),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})}
	bb.httpClient, bb.probeHTTPClient, bb.sendHTTPClient, bb.mediaHTTPClient = client, client, client, client
}

func TestEmptyResponseBodyIsAnError(t *testing.T) {
	bb, _ := newTestConnector(t)
	serveBodies(bb, map[string]string{})

	// An empty /server/info must not switch off a working Private API.
	bb.usingPrivateAPI.Store(true)
	if _, err := bb.fetchServerInfo(); err == nil {
		t.Fatal("expected an error for an empty server info body")
	}
	bb.refreshPrivateAPI()
	if !bb.usingPrivateAPI.Load() {
		t.Fatal("an empty server info body disabled the Private API")
	}

	// Catch-up and backfill must not mistake an empty body for no history.
	if _, err := bb.GetChatsWithMessagesAfter(time.Now().Add(-time.Hour)); err == nil {
		t.Fatal("expected an error for an empty chat query body")
	}
	if _, err := bb.GetMessagesSinceDate("iMessage;-;+15551234567", time.Now().Add(-time.Hour)); err == nil {
		t.Fatal("expected an error for an empty message query body")
	}
}

func TestReadReceiptResponseBodies(t *testing.T) {
	const chatID = "iMessage;-;+15551234567"
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"empty body", "", false},
		{"whitespace body", " \n", false},
		{"success", `{"status":200}`, false},
		{"null body", `null`, true},
		{"non-object body", `[]`, true},
		{"missing status", `{}`, true},
		{"failure status", `{"status":500,"message":"helper failed"}`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bb, _ := newTestConnector(t)
			serveBodies(bb, map[string]string{"/api/v1/chat/" + chatID + "/read": tc.body})
			err := bb.sendReadReceiptNow(context.Background(), chatID, time.Time{})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestEnvelopeErrorsAreRedacted(t *testing.T) {
	const secret = "super-secret-bb-pw"
	const chatID = "iMessage;-;+15551234567"
	bb, fb := newTestConnector(t)
	fb.cfg.BlueBubblesPassword = secret
	bb.usingPrivateAPI.Store(true)
	failure := `{"status":500,"message":"bad password ` + secret + `"}`
	serveBodies(bb, map[string]string{
		"/api/v1/chat/" + chatID + "/read":   failure,
		"/api/v1/chat/" + chatID + "/typing": failure,
	})

	errs := map[string]error{
		"read receipt": bb.sendReadReceiptNow(context.Background(), chatID, time.Time{}),
		"typing":       bb.SendTypingNotification(chatID, true),
	}
	for name, err := range errs {
		if err == nil {
			t.Fatalf("%s: expected an error", name)
		}
		if strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "REDACTED") {
			t.Fatalf("%s: password not redacted: %v", name, err)
		}
	}
}

func TestEditMessageRejectsEmptyTargetGUID(t *testing.T) {
	bb, _ := newTestConnector(t)
	bb.usingPrivateAPI.Store(true)
	called := false
	bb.sendHTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		called = true
		return nil, http.ErrHandlerTimeout
	})}
	if _, err := bb.EditMessage("iMessage;-;+15551234567", "", "text", 0); err == nil {
		t.Fatal("expected an error for an empty target GUID")
	}
	if called {
		t.Fatal("EditMessage sent a request for an empty target GUID")
	}
	if bb.echoes.consume("edit:", "text") {
		t.Fatal("EditMessage registered an echo for an empty target GUID")
	}
}

// BlueBubbles closes idle keep-alive connections after ~5s, and a POST that
// reuses one as it closes fails with "connection reset by peer" (#35). Every
// client must share one pool whose idle connections expire before that.
func TestHTTPClientsExpireIdleConnsBeforeServerKeepAlive(t *testing.T) {
	bb, _ := newTestConnector(t)
	var shared *http.Transport
	for _, kind := range []httpClientKind{clientDefault, clientProbe, clientSend, clientMedia} {
		tr, ok := bb.client(kind).Transport.(*http.Transport)
		if !ok {
			t.Fatalf("client %d: Transport is %T, want *http.Transport", kind, bb.client(kind).Transport)
		}
		if tr == http.DefaultTransport {
			t.Fatalf("client %d uses http.DefaultTransport", kind)
		}
		if tr.IdleConnTimeout <= 0 || tr.IdleConnTimeout >= 5*time.Second {
			t.Errorf("client %d: IdleConnTimeout = %v, want > 0 and < 5s", kind, tr.IdleConnTimeout)
		}
		if shared == nil {
			shared = tr
		} else if tr != shared {
			t.Errorf("client %d has its own transport; want one shared pool", kind)
		}
	}
}
