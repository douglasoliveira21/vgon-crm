package services

import (
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

const widgetSessionLifetime = 30 * 24 * time.Hour

func (s *AuthService) CreateWidgetSession(widgetID, conversationID, visitorID string) (string, error) {
	token, err := randomToken(32)
	if err != nil {
		return "", err
	}
	_, err = s.db.Exec(`
		INSERT INTO widget_sessions
			(id, widget_id, conversation_id, visitor_id, token_hash, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, uuid.New().String(), widgetID, conversationID, visitorID, tokenHash(token), time.Now().Add(widgetSessionLifetime))
	return token, err
}

func (s *AuthService) ValidateWidgetSession(widgetID, conversationID, visitorID, token string) bool {
	if widgetID == "" || conversationID == "" || visitorID == "" || token == "" {
		return false
	}
	var id string
	err := s.db.QueryRow(`
		UPDATE widget_sessions
		SET last_used_at = NOW()
		WHERE widget_id = $1 AND conversation_id = $2 AND visitor_id = $3
		  AND token_hash = $4 AND revoked_at IS NULL AND expires_at > NOW()
		RETURNING id
	`, widgetID, conversationID, visitorID, tokenHash(token)).Scan(&id)
	return err == nil
}

func (s *AuthService) ValidateWidgetSocket(conversationID, visitorID, token string) bool {
	if conversationID == "" || visitorID == "" || token == "" {
		return false
	}
	var id string
	err := s.db.QueryRow(`
		UPDATE widget_sessions
		SET last_used_at = NOW()
		WHERE conversation_id = $1 AND visitor_id = $2 AND token_hash = $3
		  AND revoked_at IS NULL AND expires_at > NOW()
		RETURNING id
	`, conversationID, visitorID, tokenHash(token)).Scan(&id)
	return err == nil
}

// OpenWidgetConversation returns the conversation still in progress that this
// session token belongs to, or "" when the visitor has none.
func (s *AuthService) OpenWidgetConversation(widgetID, visitorID, token, companyID string) string {
	if widgetID == "" || visitorID == "" || token == "" {
		return ""
	}
	var conversationID string
	_ = s.db.QueryRow(`
		SELECT c.id FROM widget_sessions ws
		JOIN conversations c ON c.id = ws.conversation_id
		WHERE ws.widget_id = $1 AND ws.visitor_id = $2 AND ws.token_hash = $3
		  AND ws.revoked_at IS NULL AND ws.expires_at > NOW()
		  AND c.company_id = $4 AND c.status IN ('open', 'in_progress', 'pending')
		LIMIT 1
	`, widgetID, visitorID, tokenHash(token), companyID).Scan(&conversationID)
	return conversationID
}

// HasActiveWidgetSession detects an existing valid session before the public
// widget endpoint updates contact data. A visitor ID alone is not proof of
// identity: it is stored in browser storage and can be supplied by anyone.
func (s *AuthService) HasActiveWidgetSession(widgetID, visitorID string) bool {
	var exists bool
	_ = s.db.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM widget_sessions
		WHERE widget_id = $1 AND visitor_id = $2
		  AND revoked_at IS NULL AND expires_at > NOW()
	)`, widgetID, visitorID).Scan(&exists)
	return exists
}

// ValidateActiveWidgetSession validates a visitor's existing session without
// relying on a conversation chosen by an untrusted request body.
func (s *AuthService) ValidateActiveWidgetSession(widgetID, visitorID, token string) bool {
	if widgetID == "" || visitorID == "" || token == "" {
		return false
	}
	var id string
	err := s.db.QueryRow(`
		UPDATE widget_sessions SET last_used_at = NOW()
		WHERE widget_id = $1 AND visitor_id = $2 AND token_hash = $3
		  AND revoked_at IS NULL AND expires_at > NOW()
		RETURNING id
	`, widgetID, visitorID, tokenHash(token)).Scan(&id)
	return err == nil
}

func (s *AuthService) RevokeWidgetSession(widgetID, conversationID, visitorID string) error {
	result, err := s.db.Exec(`
		UPDATE widget_sessions SET revoked_at = NOW()
		WHERE widget_id = $1 AND conversation_id = $2 AND visitor_id = $3
		  AND revoked_at IS NULL
	`, widgetID, conversationID, visitorID)
	if err != nil {
		return err
	}
	count, _ := result.RowsAffected()
	if count == 0 {
		return sql.ErrNoRows
	}
	return nil
}

var ErrWidgetSession = errors.New("sessão do widget inválida ou expirada")
