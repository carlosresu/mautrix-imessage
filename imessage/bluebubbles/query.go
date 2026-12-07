package bluebubbles

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/mautrix-imessage/imessage"
)

// maxQueryPage is the largest page BlueBubbles serves for message and chat queries.
const maxQueryPage = 1000

// queryChatMessages fetches query's page of messages and, when paginate is
// set, every later page too.
func (bb *blueBubbles) queryChatMessages(query MessageQueryRequest, paginate bool) ([]Message, error) {
	var all []Message
	for {
		bb.log.Debug().Interface("query", query).Msg("Querying chat messages")
		res, err := call[[]Message](bb, apiRequest{
			method: http.MethodGet,
			path:   "/api/v1/chat/" + query.ChatGUID + "/message",
			query:  query.params(),
		})
		if err != nil {
			return nil, err
		}
		all = append(all, res.Data...)

		page := res.Metadata
		next := page.Offset + page.Limit
		if !paginate || len(res.Data) == 0 || page.Limit <= 0 || next >= page.Total {
			return all, nil
		}
		limit := int64(maxQueryPage)
		if query.Max != nil && *query.Max > 0 {
			limit = min(int64(*query.Max), maxQueryPage)
		}
		query.Offset = int(next)
		query.Limit = int(min(limit, page.Total-next))
	}
}

func (q *MessageQueryRequest) params() map[string]string {
	m := map[string]string{
		"limit":  strconv.Itoa(q.Limit),
		"offset": strconv.Itoa(q.Offset),
		"sort":   string(q.Sort),
	}
	if q.Before != nil {
		m["before"] = strconv.FormatInt(*q.Before, 10)
	}
	if q.After != nil {
		m["after"] = strconv.FormatInt(*q.After, 10)
	}
	if len(q.With) > 0 {
		with := make([]string, len(q.With))
		for i, w := range q.With {
			with[i] = string(w)
		}
		m["with"] = strings.Join(with, ",")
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

// convertChatQueryMessages converts newest-first query results to oldest-first messages.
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
	slices.Reverse(resp)
	return resp
}

func (bb *blueBubbles) GetMessagesSinceDate(chatID string, minDate time.Time) ([]*imessage.Message, error) {
	after := minDate.UnixMilli()
	messages, err := bb.queryChatMessages(MessageQueryRequest{
		ChatGUID: chatID,
		Limit:    100,
		With:     defaultMessageQueryWith(),
		After:    &after,
		Sort:     MessageQuerySortDesc,
	}, true)
	if err != nil {
		return nil, err
	}
	return bb.convertChatQueryMessages(chatID, messages), nil
}

func (bb *blueBubbles) GetMessagesWithLimit(chatID string, limit int) ([]*imessage.Message, error) {
	messages, err := bb.queryChatMessages(MessageQueryRequest{
		ChatGUID: chatID,
		Limit:    min(limit, maxQueryPage),
		Max:      &limit,
		With:     defaultMessageQueryWith(),
		Sort:     MessageQuerySortDesc,
	}, false)
	if err != nil {
		return nil, err
	}
	return bb.convertChatQueryMessages(chatID, messages), nil
}

// messageDetails is the related data needed to bridge a message.
const messageDetails = "chats,attachment,handle,message.attributedBody,message.messageSummaryInfo,message.payloadData"

// getMessage fetches one message with the given related data ("with").
func (bb *blueBubbles) getMessage(guid, with string) (*Message, error) {
	res, err := call[Message](bb, apiRequest{
		method: http.MethodGet,
		path:   "/api/v1/message/" + guid,
		query:  map[string]string{"with": with},
	})
	if err != nil {
		return nil, err
	}
	return &res.Data, nil
}

func (bb *blueBubbles) GetMessage(guid string) (*imessage.Message, error) {
	message, err := bb.getMessage(guid, "chats")
	if err != nil {
		return nil, err
	}
	return bb.convertBBMessageToiMessage(*message)
}

// queryChats lists chats newest-activity first. With stopBeforeCreatedMs set,
// it stops paginating after a page ending in a chat whose last message is
// older than that.
func (bb *blueBubbles) queryChats(stopBeforeCreatedMs int64) ([]Chat, error) {
	query := ChatQueryRequest{
		Limit: maxQueryPage,
		With:  []ChatQueryWith{ChatQueryWithLastMessage, ChatQueryWithSMS},
		Sort:  QuerySortLastMessage,
	}
	var all []Chat
	for {
		bb.log.Debug().Interface("query", query).Msg("Querying chats")
		res, err := call[[]Chat](bb, apiRequest{method: http.MethodPost, path: "/api/v1/chat/query", body: query})
		if err != nil {
			return nil, err
		}
		all = append(all, res.Data...)
		if len(res.Data) == 0 || res.Metadata.Limit <= 0 {
			return all, nil
		}
		last := res.Data[len(res.Data)-1].LastMessage
		if stopBeforeCreatedMs > 0 && (last == nil || last.DateCreated < stopBeforeCreatedMs) {
			return all, nil
		}
		next := res.Metadata.Offset + res.Metadata.Limit
		if next >= res.Metadata.Total {
			return all, nil
		}
		query.Offset, query.Limit = next, res.Metadata.Limit
	}
}

func (bb *blueBubbles) GetChatsWithMessagesAfter(minDate time.Time) ([]imessage.ChatIdentifier, error) {
	chats, err := bb.queryChats(minDate.UnixMilli())
	if err != nil {
		return nil, err
	}
	var resp []imessage.ChatIdentifier
	for _, chat := range chats {
		if chat.LastMessage == nil || chat.LastMessage.DateCreated/1000 < minDate.Unix() {
			continue
		}
		resp = append(resp, imessage.ChatIdentifier{ChatGUID: chat.GUID, ThreadID: chat.GroupID})
	}
	return resp, nil
}
