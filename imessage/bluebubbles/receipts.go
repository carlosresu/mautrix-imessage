package bluebubbles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// SendReadReceipt enqueues a best-effort asynchronous mark-as-read request for chatID.
// Because delivery happens on the background worker, this method returns errors.ErrUnsupported
// only when Private API is disabled; HTTP/timeout failures and queue drops are logged by the worker.
func (bb *blueBubbles) SendReadReceipt(chatID, readUpTo string) error {
	bb.log.Trace().Str("chatID", chatID).Str("readUpTo", readUpTo).Msg("SendReadReceipt")

	if !bb.usingPrivateAPI.Load() {
		bb.log.Warn().Str("chatID", chatID).Msg("The private-api isn't enabled in BlueBubbles, can't send read receipt")
		return errors.ErrUnsupported
	}
	if chatID == "" || bb.stopped() {
		return nil
	}

	maxQueueAge := bb.readReceiptMaxQueueAge
	if maxQueueAge <= 0 {
		maxQueueAge = defaultReadReceiptMaxQueueAge
	}
	bb.enqueueReadReceipt(chatID, time.Now().Add(maxQueueAge))
	return nil
}

func (bb *blueBubbles) enqueueReadReceipt(chatID string, queueDeadline time.Time) {
	bb.readReceiptMu.Lock()
	if bb.readReceiptPending == nil {
		bb.readReceiptPending = make(map[string]time.Time)
	}
	if _, exists := bb.readReceiptPending[chatID]; exists {
		bb.readReceiptPending[chatID] = queueDeadline
		bb.readReceiptMu.Unlock()
		return
	}
	if len(bb.readReceiptOrder) >= readReceiptQueueSize {
		bb.readReceiptMu.Unlock()
		bb.log.Warn().Str("chatID", chatID).Int("queueSize", readReceiptQueueSize).Msg("Read receipt queue is full, dropping read receipt")
		return
	}
	bb.readReceiptOrder = append(bb.readReceiptOrder, chatID)
	bb.readReceiptPending[chatID] = queueDeadline
	notify := bb.readReceiptNotify
	bb.readReceiptMu.Unlock()

	if notify != nil {
		select {
		case notify <- struct{}{}:
		default:
		}
	}
}

func (bb *blueBubbles) dequeueReadReceipt() (string, time.Time, bool) {
	bb.readReceiptMu.Lock()
	defer bb.readReceiptMu.Unlock()
	if len(bb.readReceiptOrder) == 0 {
		return "", time.Time{}, false
	}
	chatID := bb.readReceiptOrder[0]
	copy(bb.readReceiptOrder, bb.readReceiptOrder[1:])
	bb.readReceiptOrder[len(bb.readReceiptOrder)-1] = ""
	bb.readReceiptOrder = bb.readReceiptOrder[:len(bb.readReceiptOrder)-1]
	queueDeadline := bb.readReceiptPending[chatID]
	delete(bb.readReceiptPending, chatID)
	return chatID, queueDeadline, true
}

func (bb *blueBubbles) clearPendingReadReceipts() {
	bb.readReceiptMu.Lock()
	bb.readReceiptOrder = nil
	clear(bb.readReceiptPending)
	bb.readReceiptMu.Unlock()
}

func (bb *blueBubbles) readReceiptLoop() {
	ctx := bb.context()
	notify := make(chan struct{}, 1)
	bb.readReceiptMu.Lock()
	bb.readReceiptNotify = notify
	hasPending := len(bb.readReceiptOrder) > 0
	bb.readReceiptMu.Unlock()
	if hasPending {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}
		chatID, queueDeadline, ok := bb.dequeueReadReceipt()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-notify:
				continue
			}
		}
		if ctx.Err() != nil {
			return
		}
		if err := bb.sendReadReceiptNow(ctx, chatID, queueDeadline); err != nil {
			// sendReadReceiptNow already logged why; a later read supersedes it.
			bb.log.Trace().Err(err).Str("chatID", chatID).Msg("Dropped read receipt")
		}
	}
}

func (bb *blueBubbles) sendReadReceiptNow(ctx context.Context, chatID string, queueDeadline time.Time) error {
	if !queueDeadline.IsZero() && !time.Now().Before(queueDeadline) {
		bb.log.Warn().Str("chatID", chatID).Msg("Dropping expired read receipt before sending")
		return context.DeadlineExceeded
	}

	timeout := bb.readReceiptTimeout
	if timeout <= 0 {
		timeout = defaultReadReceiptTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	path := fmt.Sprintf("/api/v1/chat/%s/read", chatID)
	reqURL, err := bb.apiURL(path, nil)
	if err != nil {
		err = bb.sanitizeError(err)
		bb.log.Warn().Err(err).Str("chatID", chatID).Msg("Failed to build read receipt URL")
		return err
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, reqURL, nil)
	if err != nil {
		err = bb.sanitizeError(err)
		bb.log.Warn().Err(err).Str("chatID", chatID).Msg("Failed to create read receipt request")
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	// Send without holding bbRequestLock so a slow mark-as-read never stalls sends or inbound lookups.
	response, err := bb.getHTTPClient(clientDefault).Do(req)
	if err != nil {
		err = bb.sanitizeError(err)
		if ctx.Err() != nil {
			bb.log.Debug().Err(err).Str("chatID", chatID).Msg("Read receipt request cancelled during shutdown")
			return err
		}
		bb.log.Warn().Err(err).Str("chatID", chatID).Msg("Failed to send read receipt to BlueBubbles")
		return err
	}
	defer response.Body.Close()

	responseBody, err := io.ReadAll(io.LimitReader(response.Body, maxReadReceiptResponseBytes))
	if err != nil {
		err = bb.sanitizeError(err)
		bb.log.Warn().Err(err).Str("chatID", chatID).Msg("Failed to read read receipt response body")
		return err
	}

	if err := checkHTTPStatus(http.MethodPost, path, response, responseBody); err != nil {
		err = bb.sanitizeError(err)
		bb.log.Warn().Err(err).Int("status", response.StatusCode).Str("chatID", chatID).Msg("BlueBubbles read receipt request failed")
		return err
	}

	if len(bytes.TrimSpace(responseBody)) > 0 {
		var res ReadReceiptResponse
		if err := json.Unmarshal(responseBody, &res); err != nil {
			bb.log.Warn().Err(err).Str("chatID", chatID).Msg("Failed to parse read receipt response")
			return err
		}
		if res.Status != 200 {
			bb.log.Warn().Any("response", res).Str("chatID", chatID).Msg("Failure when marking a chat as read")
			return errors.New("could not mark chat as read")
		}
	}

	bb.log.Trace().Str("chatID", chatID).Msg("Marked a chat as Read")
	return nil
}
