package bluebubbles

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

func (bb *blueBubbles) setResolvedHandleService(address, service string) {
	norm := normalizeParticipantAddress(address)
	if norm == "" || service == "" || service == "any" {
		return
	}
	bb.serviceCacheLock.Lock()
	if bb.resolvedHandleServices == nil {
		bb.resolvedHandleServices = make(map[string]string)
	}
	bb.resolvedHandleServices[norm] = service
	bb.serviceCacheLock.Unlock()
}

func (bb *blueBubbles) getResolvedHandleService(address string) string {
	norm := normalizeParticipantAddress(address)
	if norm == "" {
		return ""
	}
	bb.serviceCacheLock.RLock()
	svc := bb.resolvedHandleServices[norm]
	bb.serviceCacheLock.RUnlock()
	return svc
}

func (bb *blueBubbles) setChatService(chatGUID, service string) {
	if chatGUID == "" || service == "" || service == "any" {
		return
	}
	bb.serviceCacheLock.Lock()
	if bb.chatServices == nil {
		bb.chatServices = make(map[string]string)
	}
	bb.chatServices[chatGUID] = service
	bb.serviceCacheLock.Unlock()
}

func (bb *blueBubbles) getChatService(chatGUID string) string {
	if chatGUID == "" {
		return ""
	}
	bb.serviceCacheLock.RLock()
	svc := bb.chatServices[chatGUID]
	bb.serviceCacheLock.RUnlock()
	return svc
}

func (bb *blueBubbles) lookupHandleService(address string) string {
	norm := normalizeParticipantAddress(address)
	if norm == "" {
		return ""
	}
	var resp ResolveIdentifierResponse
	if err := bb.apiProbeGet(fmt.Sprintf("/api/v1/handle/%s", norm), nil, &resp); err != nil {
		return ""
	}
	if resp.Data.Service != "" && resp.Data.Service != "any" {
		bb.setResolvedHandleService(norm, resp.Data.Service)
		return resp.Data.Service
	}
	return ""
}

func (bb *blueBubbles) ResolveIdentifier(address string) (string, error) {
	bb.log.Trace().Str("address", address).Msg("ResolveIdentifier")

	var identifierResponse ResolveIdentifierResponse

	var handle = address
	if !strings.Contains(address, "@") {
		handle = "+" + numericOnly(address)
	}

	err := bb.apiGet(fmt.Sprintf("/api/v1/handle/%s", handle), nil, &identifierResponse)
	if err != nil {
		var statusErr *HTTPStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound {
			// BlueBubbles only records handles in chat.db after at least one message has been
			// exchanged, so first-contact DMs return HTTP 404. Reuse any cached service first,
			// otherwise default to iMessage so starting a brand-new DM is possible.
			if cachedSvc := bb.getResolvedHandleService(handle); cachedSvc != "" {
				return cachedSvc + ";-;" + handle, nil
			}
			bb.log.Debug().Str("address", address).Str("handle", handle).Msg("Handle not found in BlueBubbles (404); assuming 'iMessage' service")
			return "iMessage;-;" + handle, nil
		}
		bb.log.Error().Err(err).Any("response", identifierResponse).Str("address", address).Str("handle", handle).Msg("Failure when Resolving Identifier")
		return "", err
	}

	if identifierResponse.Data.Service == "" || identifierResponse.Data.Address == "" {
		bb.log.Warn().Any("response", identifierResponse).Str("address", address).Msg("No results found for provided identifier. Assuming 'iMessage' service.")
		return "iMessage;-;" + handle, nil
	}

	bb.setResolvedHandleService(identifierResponse.Data.Address, identifierResponse.Data.Service)

	// On macOS Sequoia+, chat.db stores many DM chats under the "any;-;" prefix
	// regardless of whether the handle resolves to iMessage, SMS, or RCS.
	// Reuse an existing "any;-;" chat when present to avoid splitting portals.
	if anyGUID := bb.lookupExistingAnyChat(identifierResponse.Data.Address); anyGUID != "" {
		return anyGUID, nil
	}

	return identifierResponse.Data.Service + ";-;" + identifierResponse.Data.Address, nil
}

func (bb *blueBubbles) lookupExistingAnyChat(address string) string {
	if address == "" {
		return ""
	}
	candidate := "any;-;" + address
	var chatResp ChatResponse
	if err := bb.apiProbeGet(fmt.Sprintf("/api/v1/chat/%s", candidate), nil, &chatResp); err != nil {
		return ""
	}
	if chatResp.Data != nil && chatResp.Data.GUID != "" {
		return chatResp.Data.GUID
	}
	return ""
}
