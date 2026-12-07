package bluebubbles

import (
	"fmt"
	"math"
	"time"

	"go.mau.fi/mautrix-imessage/imessage"
)

func (bb *blueBubbles) queryChatMessages(query MessageQueryRequest, allResults []Message, paginate bool) ([]Message, error) {
	bb.log.Info().Interface("query", query).Msg("queryChatMessages")

	var resp MessageQueryResponse
	err := bb.apiGet(fmt.Sprintf("/api/v1/chat/%s/message", query.ChatGUID), bb.messageQueryRequestToMap(&query), &resp)
	if err != nil {
		return nil, err
	}

	allResults = append(allResults, resp.Data...)

	nextPageOffset := resp.Metadata.Offset + resp.Metadata.Limit

	// Determine the limit for the next page
	var nextLimit int
	if query.Max != nil && *query.Max > 0 {
		nextLimit = int(math.Min(float64(*query.Max), 1000))
	} else {
		nextLimit = 1000
	}

	// If there are more messages to fetch and pagination is enabled
	if paginate && len(resp.Data) > 0 && resp.Metadata.Limit > 0 && (nextPageOffset < resp.Metadata.Total) {
		// If the next page offset exceeds the maximum limit, adjust the query
		if nextLimit > 0 && nextPageOffset+int64(nextLimit) > resp.Metadata.Total {
			nextLimit = int(resp.Metadata.Total - nextPageOffset)
		}

		// Update the query with the new offset and limit
		query.Offset = int(nextPageOffset)
		query.Limit = nextLimit

		// Recursively call the function for the next page
		return bb.queryChatMessages(query, allResults, paginate)
	}

	return allResults, nil
}

func (bb *blueBubbles) messageQueryRequestToMap(req *MessageQueryRequest) map[string]string {
	m := make(map[string]string)

	m["limit"] = fmt.Sprintf("%d", req.Limit)
	m["offset"] = fmt.Sprintf("%d", req.Offset)
	m["sort"] = string(req.Sort)

	if req.Before != nil {
		m["before"] = fmt.Sprintf("%d", *req.Before)
	}

	if req.After != nil {
		m["after"] = fmt.Sprintf("%d", *req.After)
	}

	// Handling slice of MessageQueryWith
	if len(req.With) > 0 {
		with := ""
		for index, withItem := range req.With {
			if index == 0 {
				with = string(withItem)
			} else {
				with = with + "," + string(withItem)
			}
		}
		m["with"] = with
	}

	return m
}

func defaultMessageQueryWith() []MessageQueryWith {
	return []MessageQueryWith{
		MessageQueryWithChat,
		MessageQueryWithChatParticipants,
		MessageQueryWithAttachment,
		MessageQueryWithHandle,
		MessageQueryWithAttributeBody,
		MessageQueryWithMessageSummary,
		MessageQueryWithPayloadData,
	}
}

func (bb *blueBubbles) convertChatQueryMessages(chatID string, messages []Message) []*imessage.Message {
	resp := make([]*imessage.Message, 0, len(messages))
	for _, msg := range messages {
		if len(msg.Chats) == 0 {
			msg.Chats = []Chat{{GUID: chatID}}
		}
		converted, err := bb.convertBBMessageToiMessage(msg)
		if err != nil {
			bb.log.Warn().Err(err).Str("guid", msg.GUID).Msg("Failed to convert message from BlueBubbles format to Matrix format")
			continue
		}
		resp = append(resp, converted)
	}
	return reverseList(resp)
}

func (bb *blueBubbles) GetMessagesSinceDate(chatID string, minDate time.Time) (resp []*imessage.Message, err error) {
	bb.log.Trace().Str("chatID", chatID).Time("minDate", minDate).Msg("GetMessagesSinceDate")

	after := minDate.UnixNano() / int64(time.Millisecond)
	request := MessageQueryRequest{
		ChatGUID: chatID,
		Limit:    100,
		Offset:   0,
		With:     defaultMessageQueryWith(),
		After:    &after,
		Sort:     MessageQuerySortDesc,
	}

	messages, err := bb.queryChatMessages(request, []Message{}, true)
	if err != nil {
		bb.log.Error().Err(err).Interface("request", request).Str("chatID", chatID).Time("minDate", minDate).Str("search", "GetMessagesSinceDate").Msg("Failed to query chat Messages")
		return nil, err
	}

	return bb.convertChatQueryMessages(chatID, messages), nil
}

func (bb *blueBubbles) GetMessagesWithLimit(chatID string, limit int) (resp []*imessage.Message, err error) {
	bb.log.Trace().Str("chatID", chatID).Int("limit", limit).Msg("GetMessagesWithLimit")

	queryLimit := limit
	if queryLimit > 1000 {
		queryLimit = 1000
	}

	request := MessageQueryRequest{
		ChatGUID: chatID,
		Limit:    queryLimit,
		Max:      &limit,
		Offset:   0,
		With:     defaultMessageQueryWith(),
		Sort:     MessageQuerySortDesc,
	}

	messages, err := bb.queryChatMessages(request, []Message{}, false)
	if err != nil {
		bb.log.Error().Err(err).Interface("request", request).Str("chatID", chatID).Int("limit", limit).Str("search", "GetMessagesWithLimit").Msg("Failed to query chat Messages")
		return nil, err
	}

	return bb.convertChatQueryMessages(chatID, messages), nil
}

func (bb *blueBubbles) getMessage(guid string) (*Message, error) {
	bb.log.Trace().Str("guid", guid).Msg("getMessage")

	var messageResponse MessageResponse

	err := bb.apiGet(fmt.Sprintf("/api/v1/message/%s", guid), map[string]string{
		"with": "chats",
	}, &messageResponse)
	if err != nil {
		return nil, err
	}

	return &messageResponse.Data, nil
}

func (bb *blueBubbles) getMessageWithDetails(guid string) (*Message, error) {
	bb.log.Trace().Str("guid", guid).Msg("getMessageWithDetails")

	var messageResponse MessageResponse
	err := bb.apiGet(fmt.Sprintf("/api/v1/message/%s", guid), map[string]string{
		"with": "chats,attachment,handle,message.attributedBody,message.messageSummaryInfo,message.payloadData",
	}, &messageResponse)
	if err != nil {
		return nil, err
	}

	return &messageResponse.Data, nil
}

func (bb *blueBubbles) GetMessage(guid string) (resp *imessage.Message, err error) {
	bb.log.Trace().Str("guid", guid).Msg("GetMessage")

	message, err := bb.getMessage(guid)

	if err != nil {
		bb.log.Err(err).Str("guid", guid).Any("response", message).Msg("Failed to get a message from BlueBubbles")

		return nil, err
	}

	resp, err = bb.convertBBMessageToiMessage(*message)

	if err != nil {
		bb.log.Err(err).Str("guid", guid).Any("response", message).Msg("Failed to parse a message from BlueBubbles")

		return nil, err
	}

	return resp, nil
}

func (bb *blueBubbles) queryChatsWithStop(query ChatQueryRequest, allResults []Chat, stopBeforeCreatedMs int64) ([]Chat, error) {
	bb.log.Debug().Interface("query", query).Msg("queryChats")

	var resp ChatQueryResponse
	err := bb.apiPost("/api/v1/chat/query", query, &resp)
	if err != nil {
		return nil, err
	}

	allResults = append(allResults, resp.Data...)

	if len(resp.Data) == 0 || resp.Metadata.Limit <= 0 {
		return allResults, nil
	}

	if stopBeforeCreatedMs > 0 && query.Sort == QuerySortLastMessage {
		lastChat := resp.Data[len(resp.Data)-1]
		if lastChat.LastMessage == nil || lastChat.LastMessage.DateCreated < stopBeforeCreatedMs {
			return allResults, nil
		}
	}

	nextPageOffset := resp.Metadata.Offset + resp.Metadata.Limit
	if nextPageOffset < resp.Metadata.Total {
		query.Offset = nextPageOffset
		query.Limit = resp.Metadata.Limit
		return bb.queryChatsWithStop(query, allResults, stopBeforeCreatedMs)
	}

	return allResults, nil
}

func (bb *blueBubbles) GetChatsWithMessagesAfter(minDate time.Time) (resp []imessage.ChatIdentifier, err error) {
	bb.log.Trace().Time("minDate", minDate).Msg("GetChatsWithMessagesAfter")

	request := ChatQueryRequest{
		Limit:  1000,
		Offset: 0,
		With: []ChatQueryWith{
			ChatQueryWithLastMessage,
			ChatQueryWithSMS,
		},
		Sort: QuerySortLastMessage,
	}

	chats, err := bb.queryChatsWithStop(request, []Chat{}, minDate.UnixMilli())
	if err != nil {
		bb.log.Error().Err(err).Time("minDate", minDate).Str("search", "GetChatsWithMessagesAfter").Msg("Failed to search for chats")
		return nil, err
	}

	for _, chat := range chats {
		if chat.LastMessage == nil {
			continue
		}
		if (chat.LastMessage.DateCreated / 1000) < minDate.Unix() {
			continue
		}
		resp = append(resp, imessage.ChatIdentifier{
			ChatGUID: chat.GUID,
			ThreadID: chat.GroupID,
		})
	}

	return resp, nil
}

func reverseList(input []*imessage.Message) []*imessage.Message {
	// Get the length of the slice
	length := len(input)

	// Create a new slice to store the reversed elements
	reversed := make([]*imessage.Message, length)

	// Iterate over the original slice in reverse order
	for i, value := range input {
		reversed[length-i-1] = value
	}

	return reversed
}
