package bluebubbles

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

func (bb *blueBubbles) setWS(ws *websocket.Conn) {
	bb.wsMu.Lock()
	bb.ws = ws
	bb.wsMu.Unlock()
}

func (bb *blueBubbles) getWS() *websocket.Conn {
	bb.wsMu.Lock()
	ws := bb.ws
	bb.wsMu.Unlock()
	return ws
}

func (bb *blueBubbles) writeWSMessage(messageType int, data []byte) error {
	ws := bb.getWS()
	if ws == nil {
		return errors.New("websocket is not connected")
	}
	bb.wsWriteLock.Lock()
	defer bb.wsWriteLock.Unlock()
	_ = ws.SetWriteDeadline(time.Now().Add(defaultWSWriteTimeout))
	return ws.WriteMessage(messageType, data)
}

func (bb *blueBubbles) applyHandshakePayload(payload []byte) {
	var hs SocketIOHandshake
	if err := json.Unmarshal(payload, &hs); err != nil {
		bb.log.Warn().Err(err).Msg("Failed to parse Socket.IO handshake")
		return
	}
	if hs.PingInterval > 0 || hs.PingTimeout > 0 {
		timeout := time.Duration(hs.PingInterval+hs.PingTimeout)*time.Millisecond + 15*time.Second
		if timeout > 0 {
			bb.wsReadTimeout.Store(int64(timeout))
		}
		bb.log.Debug().Int64("pingIntervalMs", hs.PingInterval).Int64("pingTimeoutMs", hs.PingTimeout).Msg("Connected to BlueBubbles Socket.IO")
	}
}

func (bb *blueBubbles) connectToWebSocket() (*websocket.Conn, error) {
	wsURL, err := bb.wsURL()
	if err != nil {
		return nil, err
	}
	handshakeTimeout := bb.wsHandshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = defaultWSHandshakeTimeout
	}

	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = handshakeTimeout
	ws, resp, err := dialer.DialContext(bb.context(), wsURL, nil)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, bb.sanitizeError(err)
	}

	deadline := time.Now().Add(handshakeTimeout)
	_ = ws.SetWriteDeadline(deadline)
	if err := ws.WriteMessage(websocket.TextMessage, []byte("40")); err != nil {
		_ = ws.Close()
		return nil, err
	}

	// Wait for the server's Socket.IO namespace acceptance ("40") within the handshake deadline.
	for {
		if err := bb.context().Err(); err != nil {
			_ = ws.Close()
			return nil, err
		}
		_ = ws.SetReadDeadline(deadline)
		_, payload, err := ws.ReadMessage()
		if err != nil {
			_ = ws.Close()
			return nil, fmt.Errorf("failed waiting for BlueBubbles Socket.IO namespace acknowledgment: %w", err)
		}

		switch {
		case bytes.HasPrefix(payload, []byte("0{")):
			bb.applyHandshakePayload(payload[1:])
		case bytes.Equal(payload, []byte("2")):
			_ = ws.SetWriteDeadline(deadline)
			if err := ws.WriteMessage(websocket.TextMessage, []byte("3")); err != nil {
				_ = ws.Close()
				return nil, fmt.Errorf("failed to write pong during handshake: %w", err)
			}
		case bytes.HasPrefix(payload, []byte("2")):
			_ = ws.SetWriteDeadline(deadline)
			if err := ws.WriteMessage(websocket.TextMessage, append([]byte("3"), payload[1:]...)); err != nil {
				_ = ws.Close()
				return nil, fmt.Errorf("failed to write probe pong during handshake: %w", err)
			}
		case bytes.HasPrefix(payload, []byte("40")):
			bb.log.Debug().Msg("BlueBubbles Socket.IO namespace connected")
			return ws, nil
		case bytes.HasPrefix(payload, []byte("44")):
			_ = ws.Close()
			return nil, fmt.Errorf("BlueBubbles Socket.IO namespace rejected: %s", strings.TrimSpace(string(payload[2:])))
		case bytes.HasPrefix(payload, []byte("41")):
			_ = ws.Close()
			return nil, errors.New("BlueBubbles websocket disconnected during handshake")
		}
	}
}

func (bb *blueBubbles) wsLoop() {
	for {
		err := bb.pollMessages()
		if err == nil {
			continue
		}
		if bb.context().Err() != nil {
			bb.log.Debug().Msg("BlueBubbles WebSocket loop stopped")
			return
		}
		bb.log.Error().Err(err).Msg("Error polling messages from WebSocket")
		bb.wsConnected.Store(false)
		bb.disconnectedAt.CompareAndSwap(0, time.Now().UnixNano())
		bb.healthMu.Lock()
		bb.lastDisconnectErr = err.Error()
		bb.healthMu.Unlock()
		bb.stopListening()
		bb.sendBridgeState("TRANSIENT_DISCONNECT", "bb-ws-disconnected", err.Error())

		if !bb.reconnect() {
			return
		}
	}
}

func (bb *blueBubbles) pollMessages() error {
	ws := bb.getWS()
	if ws == nil {
		return errors.New("websocket is not connected")
	}

	readTimeout := time.Duration(bb.wsReadTimeout.Load())
	if readTimeout <= 0 {
		readTimeout = defaultWSReadTimeout
	}
	_ = ws.SetReadDeadline(time.Now().Add(readTimeout))

	_, payload, err := ws.ReadMessage()
	if err != nil {
		return err
	}

	// Engine.IO v4 open handshake: 0{"sid":"...","pingInterval":25000,"pingTimeout":20000}
	if bytes.HasPrefix(payload, []byte("0{")) {
		bb.applyHandshakePayload(payload[1:])
		return nil
	}

	// Engine.IO v4 ping ("2" or "2probe") -> pong ("3" or "3probe")
	if bytes.Equal(payload, []byte("2")) {
		bb.log.Debug().Msg("Received ping from BlueBubbles websocket")
		if err := bb.writeWSMessage(websocket.TextMessage, []byte("3")); err != nil {
			return fmt.Errorf("failed to write pong: %w", err)
		}
		return nil
	}
	if bytes.HasPrefix(payload, []byte("2")) {
		pong := append([]byte("3"), payload[1:]...)
		if err := bb.writeWSMessage(websocket.TextMessage, pong); err != nil {
			return fmt.Errorf("failed to write probe pong: %w", err)
		}
		return nil
	}

	// Socket.IO v4 namespace connect ack ("40...")
	if bytes.HasPrefix(payload, []byte("40")) {
		bb.log.Debug().Msg("BlueBubbles Socket.IO namespace connected")
		return nil
	}

	// Socket.IO v4 namespace connect error ("44...")
	if bytes.HasPrefix(payload, []byte("44")) {
		return fmt.Errorf("BlueBubbles Socket.IO namespace error: %s", strings.TrimSpace(string(payload[2:])))
	}

	// Socket.IO v4 namespace disconnect ("41...")
	if bytes.HasPrefix(payload, []byte("41")) {
		return errors.New("BlueBubbles websocket requested disconnect")
	}

	if bytes.HasPrefix(payload, []byte("42")) {
		payload = bytes.TrimPrefix(payload, []byte("42"))

		var incomingWebsocketMessage []json.RawMessage
		if err := json.Unmarshal(payload, &incomingWebsocketMessage); err != nil {
			bb.log.Error().Err(err).Msg("Error parsing message from BlueBubbles websocket")
			return nil
		}
		if len(incomingWebsocketMessage) < 1 {
			bb.log.Warn().Msg("Received empty event array from BlueBubbles websocket")
			return nil
		}

		var websocketMessageType string
		if err := json.Unmarshal(incomingWebsocketMessage[0], &websocketMessageType); err != nil {
			bb.log.Error().Err(err).Msg("Error parsing message type from BlueBubbles websocket")
			return nil
		}
		if len(incomingWebsocketMessage) < 2 {
			bb.log.Warn().Str("event", websocketMessageType).Msg("Received BlueBubbles websocket event without payload")
			return nil
		}
		bb.lastEventAt.Store(time.Now().UnixNano())

		switch websocketMessageType {
		case NewMessage:
			err = bb.handleNewMessage(incomingWebsocketMessage[1])
			if err != nil {
				bb.log.Error().Err(err).Msg("Error handling new message")
			}
		case MessageSendError:
			err = bb.handleMessageSendError(incomingWebsocketMessage[1])
			if err != nil {
				bb.log.Error().Err(err).Msg("Error handling message send error")
			}
		case MessageUpdated:
			err = bb.handleMessageUpdated(incomingWebsocketMessage[1])
			if err != nil {
				bb.log.Error().Err(err).Msg("Error handling message updated")
			}
		case ParticipantRemoved:
			err = bb.handleParticipantRemoved(incomingWebsocketMessage[1])
			if err != nil {
				bb.log.Error().Err(err).Msg("Error handling participant removed")
			}
		case ParticipantAdded:
			err = bb.handleParticipantAdded(incomingWebsocketMessage[1])
			if err != nil {
				bb.log.Error().Err(err).Msg("Error handling participant added")
			}
		case ParticipantLeft:
			err = bb.handleParticipantLeft(incomingWebsocketMessage[1])
			if err != nil {
				bb.log.Error().Err(err).Msg("Error handling participant left")
			}
		case GroupIconChanged:
			err = bb.handleGroupIconChanged(incomingWebsocketMessage[1])
			if err != nil {
				bb.log.Error().Err(err).Msg("Error handling group icon changed")
			}
		case GroupIconRemoved:
			err = bb.handleGroupIconRemoved(incomingWebsocketMessage[1])
			if err != nil {
				bb.log.Error().Err(err).Msg("Error handling group icon removed")
			}
		case ChatReadStatusChanged:
			err = bb.handleChatReadStatusChanged(incomingWebsocketMessage[1])
			if err != nil {
				bb.log.Error().Err(err).Msg("Error handling chat read status changed")
			}
		case TypingIndicator:
			err = bb.handleTypingIndicator(incomingWebsocketMessage[1])
			if err != nil {
				bb.log.Error().Err(err).Msg("Error handling typing indicator")
			}
		case GroupNameChanged:
			err = bb.handleGroupNameChanged(incomingWebsocketMessage[1])
			if err != nil {
				bb.log.Error().Err(err).Msg("Error handling group name changed")
			}
		case IMessageAliasRemoved:
			err = bb.handleIMessageAliasRemoved(incomingWebsocketMessage[1])
			if err != nil {
				bb.log.Error().Err(err).Msg("Error handling iMessage alias removed")
			}
		default:
			bb.log.Warn().Str("WebsocketMessageType", websocketMessageType).Msg("Unknown websocket message type")
		}
	}
	return nil
}

func (bb *blueBubbles) reconnect() bool {
	baseDelay := bb.reconnectBaseDelay
	if baseDelay <= 0 {
		baseDelay = defaultReconnectBaseDelay
	}
	maxDelay := bb.reconnectMaxDelay
	if maxDelay <= 0 {
		maxDelay = defaultReconnectMaxDelay
	}

	delay := baseDelay
	attempt := 0
	for {
		attempt++
		// Apply ±20% jitter so reconnects don't synchronize
		jitterFactor := 0.8 + rand.Float64()*0.4
		sleepTime := time.Duration(float64(delay) * jitterFactor)
		bb.log.Info().Int("attempt", attempt).Dur("sleepTime", sleepTime).Msg("Sleeping before reconnecting to BlueBubbles WebSocket...")

		timer := time.NewTimer(sleepTime)
		select {
		case <-bb.context().Done():
			timer.Stop()
			return false
		case <-timer.C:
		}

		ws, err := bb.connectToWebSocket()
		if err != nil {
			bb.log.Error().Err(err).Int("attempt", attempt).Msg("Error reconnecting to BlueBubbles WebSocket")
			delay *= 2
			if delay > maxDelay {
				delay = maxDelay
			}
			continue
		}

		bb.setWS(ws)
		now := time.Now()
		prevDisconnect := bb.disconnectedAt.Swap(0)
		bb.wsConnected.Store(true)
		bb.connectedSince.Store(now.UnixNano())
		bb.reconnectCount.Add(1)
		bb.healthMu.Lock()
		bb.lastDisconnectErr = ""
		bb.healthMu.Unlock()

		bb.refreshPrivateAPI()
		bb.sendBridgeState("CONNECTED", "", "")
		bb.log.Info().Int("attempt", attempt).Msg("Successfully reconnected to BlueBubbles WebSocket")

		catchUpSince := bb.computeCatchUpSince(prevDisconnect, now)
		go bb.runReconnectCatchUp(catchUpSince)
		return true
	}
}

func (bb *blueBubbles) stopListening() {
	bb.wsConnected.Store(false)
	bb.wsMu.Lock()
	ws := bb.ws
	bb.ws = nil
	bb.wsMu.Unlock()

	if ws != nil {
		bb.wsWriteLock.Lock()
		_ = ws.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if err := ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")); err != nil {
			bb.log.Debug().Err(err).Msg("Failed to send WebSocket close frame")
		}
		bb.wsWriteLock.Unlock()
		_ = ws.Close()
	}
}

func (bb *blueBubbles) wsURL() (string, error) {
	rawURL := strings.TrimSpace(bb.bridge.GetConnectorConfig().BlueBubblesURL)
	if rawURL == "" {
		return "", errors.New("bluebubbles_url is not configured")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		bb.log.Error().Err(err).Msg("Error parsing BlueBubbles URL")
		return "", fmt.Errorf("invalid bluebubbles_url: %w", err)
	}

	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported bluebubbles_url scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("invalid bluebubbles_url: missing host")
	}

	u.Path = bb.joinBasePath(u.Path, "socket.io/")

	q := u.Query()
	q.Set("guid", bb.bridge.GetConnectorConfig().BlueBubblesPassword)
	q.Set("EIO", "4")
	q.Set("transport", "websocket")
	u.RawQuery = q.Encode()

	return u.String(), nil
}
