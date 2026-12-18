package handlers

import (
	"database/sql"
	"encoding/json"

	"github.com/evocrm/backend/internal/middleware"
	ws "github.com/evocrm/backend/internal/websocket"
)

// Events that carry what a customer and the team said.
var conversationEvents = map[string]bool{
	ws.EventNewMessage: true, ws.EventMessageStatus: true, ws.EventConversationNew: true,
	ws.EventConversationUpdate: true, ws.EventTyping: true, "message_deleted": true, "conversation_closed": true,
}

// LiveEventAuthorizer decides which live events reach a connected screen: a
// role without conversations (marketing, finance) gets none of them, and the
// restricted ones only those of conversations they may open.
func LiveEventAuthorizer(db *sql.DB) func(*ws.Client, *ws.WSMessage) bool {
	return func(client *ws.Client, message *ws.WSMessage) bool {
		if !middleware.RoleHasPermission(client.RoleSlug, "conversations.own") {
			return !conversationEvents[message.Event]
		}
		if !middleware.RestrictedConversations(client.RoleSlug) {
			return true
		}
		var payload map[string]interface{}
		if json.Unmarshal(message.Data, &payload) != nil {
			return false
		}
		conversationID, _ := payload["conversation_id"].(string)
		if conversationID == "" {
			conversationID, _ = payload["id"].(string)
		}
		if conversationID == "" {
			return true
		}
		return middleware.CanAccessConversation(db, conversationID, client.CompanyID, client.UserID, client.RoleSlug)
	}
}
