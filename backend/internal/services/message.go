package services

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evocrm/backend/internal/middleware"
	"github.com/evocrm/backend/internal/models"
	"github.com/evocrm/backend/internal/websocket"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/redis/go-redis/v9"
)

// truncatePreview cuts s to at most maxBytes bytes without splitting a
// multi-byte UTF-8 rune in half (common in PT-BR text with á, ã, ç, é, etc.),
// which would otherwise store/broadcast an invalid byte sequence.
func truncatePreview(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	b := s[:maxBytes]
	for len(b) > 0 {
		r, size := utf8.DecodeLastRuneInString(b)
		if r != utf8.RuneError || size != 1 {
			break
		}
		b = b[:len(b)-1]
	}
	return b
}

// mediaPreviewLabel gives the conversation list a readable fallback for a
// media message that has no caption to use as its preview (audio never has
// one at all; images/videos/stickers often don't either).
func mediaPreviewLabel(msgType string) string {
	switch msgType {
	case "image":
		return "📷 Imagem"
	case "video":
		return "🎥 Vídeo"
	case "audio":
		return "🎵 Áudio"
	case "document":
		return "📄 Documento"
	case "sticker":
		return "😀 Figurinha"
	case "gif":
		return "🎞️ GIF"
	default:
		// Every media type is listed above, so anything else is a text
		// message. Returning a generic "attachment" label here made
		// contentless non-media events look like a file the contact sent.
		return ""
	}
}

type MessageService struct {
	db    *sql.DB
	redis *redis.Client
	wsHub *websocket.Hub
}

func NewMessageService(db *sql.DB, rdb *redis.Client, wsHub *websocket.Hub) *MessageService {
	return &MessageService{db: db, redis: rdb, wsHub: wsHub}
}

// SendTextMessageRequest represents a text message send request
type SendTextMessageRequest struct {
	ConversationID string `json:"conversation_id"`
	Content        string `json:"content"`
	IsPrivate      bool   `json:"is_private"`
	ReplyToID      string `json:"reply_to_id"`
}

// GetConversationMessages returns messages for a conversation
func (s *MessageService) GetConversationMessages(conversationID, companyID string, limit, offset int) ([]models.Message, error) {
	if limit == 0 {
		limit = 50
	}

	rows, err := s.db.Query(`
		SELECT m.id, m.conversation_id, m.company_id, m.sender_type, m.sender_id,
			   m.content, COALESCE(m.message_type, 'text'), m.media_url, m.media_mime_type, m.media_filename,
			   m.external_id, COALESCE(m.status, 'sent'), COALESCE(m.is_private, false), COALESCE(m.metadata, '{}'::jsonb), COALESCE(m.created_at, NOW()),
			   CASE
			     WHEN m.sender_type = 'bot' THEN COALESCE(NULLIF(m.metadata ->> 'bot_name', ''), 'Assistente')
			     ELSE COALESCE(u.name, NULLIF(m.metadata ->> 'sender_name', ''), c.name, 'Contato')
			   END as sender_name,
			   COALESCE(u.avatar_url, c.avatar_url) as sender_avatar_url,
			   m.reply_to_content, m.reply_to_sender
		FROM messages m
		LEFT JOIN users u ON m.sender_type = 'user' AND m.sender_id = u.id
		LEFT JOIN contacts c ON m.sender_type = 'contact' AND m.sender_id = c.id
		WHERE m.conversation_id = $1 AND m.company_id = $2
		ORDER BY m.created_at DESC, m.id DESC
		LIMIT $3 OFFSET $4
	`, conversationID, companyID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch messages: %w", err)
	}
	defer rows.Close()

	var messages []models.Message
	for rows.Next() {
		var msg models.Message
		err := rows.Scan(
			&msg.ID, &msg.ConversationID, &msg.CompanyID, &msg.SenderType, &msg.SenderID,
			&msg.Content, &msg.MessageType, &msg.MediaURL, &msg.MediaMimeType, &msg.MediaFilename,
			&msg.ExternalID, &msg.Status, &msg.IsPrivate, &msg.Metadata, &msg.CreatedAt,
			&msg.SenderName, &msg.SenderAvatarURL, &msg.ReplyToContent, &msg.ReplyToSender,
		)
		if err != nil {
			continue
		}
		messages = append(messages, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read messages: %w", err)
	}

	// The query above is anchored to the most recent message (DESC) so that
	// offset-based pagination ("load older") walks backward through history
	// starting from "now" instead of starting at the oldest message ever sent.
	// Reverse back to ascending order, which is what the chat UI renders.
	for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
		messages[i], messages[j] = messages[j], messages[i]
	}

	return messages, nil
}

// SaveAndSendMessage saves a message and sends it via WhatsApp
func (s *MessageService) SaveAndSendMessage(companyID, userID string, req *SendTextMessageRequest) (*models.Message, error) {
	msgID := uuid.New().String()

	// Every write below addresses the conversation by id alone, so a request
	// carrying another tenant's conversation id would have appended a message
	// to their thread and overwritten their preview. This is the one place
	// all text sends pass through, so the ownership check belongs here.
	var owned bool
	if err := s.db.QueryRow(
		`SELECT EXISTS (SELECT 1 FROM conversations WHERE id = $1 AND company_id = $2)`,
		req.ConversationID, companyID,
	).Scan(&owned); err != nil {
		return nil, fmt.Errorf("failed to verify conversation: %w", err)
	} else if !owned {
		return nil, fmt.Errorf("conversation not found")
	}

	if !req.IsPrivate {
		if err := pauseConversationAutomationState(s.db, req.ConversationID); err != nil {
			return nil, fmt.Errorf("failed to pause automation: %w", err)
		}
	}

	// Saved with the message, so colleagues see the quote as it arrives.
	var replyToID, replyToContent, replyToSender *string
	if req.ReplyToID != "" {
		if err := s.db.QueryRow(`
			SELECT m.id::text, COALESCE(NULLIF(m.content, ''), '📎 Mídia'),
			       CASE m.sender_type WHEN 'contact' THEN COALESCE(c.name, 'Contato')
			                          WHEN 'user' THEN COALESCE(u.name, 'Atendente') ELSE 'Assistente' END
			FROM messages m
			LEFT JOIN users u ON m.sender_type = 'user' AND m.sender_id = u.id
			LEFT JOIN conversations conv ON conv.id = m.conversation_id
			LEFT JOIN contacts c ON c.id = conv.contact_id
			WHERE m.id = $1 AND m.company_id = $2
		`, req.ReplyToID, companyID).Scan(&replyToID, &replyToContent, &replyToSender); err != nil {
			log.Printf("[MESSAGE] failed to load the message quoted by %s: %v", msgID, err)
		}
	}

	_, err := s.db.Exec(`
		INSERT INTO messages (id, conversation_id, company_id, sender_type, sender_id, content, message_type, is_private, status,
			reply_to_id, reply_to_content, reply_to_sender)
		VALUES ($1, $2, $3, 'user', $4, $5, 'text', $6, 'sent', $7, $8, $9)
	`, msgID, req.ConversationID, companyID, userID, req.Content, req.IsPrivate, replyToID, replyToContent, replyToSender)
	if err != nil {
		return nil, fmt.Errorf("failed to save message: %w", err)
	}

	// Update conversation. A note is not part of the talk with the customer, so
	// it neither becomes the preview nor moves the conversation up the list.
	if !req.IsPrivate {
		preview := truncatePreview(req.Content, 100)
		if _, err := s.db.Exec(`
			UPDATE conversations SET last_message_at = NOW(), last_message_preview = $1, updated_at = NOW()
			WHERE id = $2 AND company_id = $3
		`, preview, req.ConversationID, companyID); err != nil {
			log.Printf("[MESSAGE] failed to update conversation %s preview: %v", req.ConversationID, err)
		}
	}

	msg := &models.Message{
		ID:             msgID,
		ConversationID: req.ConversationID,
		CompanyID:      companyID,
		SenderType:     "user",
		SenderID:       &userID,
		Content:        &req.Content,
		MessageType:    "text",
		IsPrivate:      req.IsPrivate,
		ReplyToContent: replyToContent,
		ReplyToSender:  replyToSender,
		Status:         "sent",
		CreatedAt:      time.Now(),
	}

	// Broadcast to the team. The customer's chat listens to another room.
	s.wsHub.BroadcastToCompany(companyID, websocket.EventNewMessage, msg)
	if req.IsPrivate {
		s.notifyMentions(companyID, userID, req.ConversationID, req.Content)
	}

	return msg, nil
}

// notifyMentions alerts the colleagues named as "@Nome" in an internal note.
func (s *MessageService) notifyMentions(companyID, authorID, conversationID, content string) {
	if !strings.Contains(content, "@") {
		return
	}
	rows, err := s.db.Query(`
		SELECT id::text, name FROM users
		WHERE company_id = $1 AND is_active = true AND COALESCE(name, '') <> ''
		ORDER BY LENGTH(name) DESC
	`, companyID)
	if err != nil {
		log.Printf("[MESSAGE] failed to list users for mentions: %v", err)
		return
	}
	defer rows.Close()

	author, mentioned := "Um colega", []string{}
	rest := strings.ToLower(content)
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) != nil {
			continue
		}
		if id == authorID {
			author = name
		}
		// Longest names first, each taken out once found, so "@Ana Paula"
		// does not also call "Ana".
		if token := "@" + strings.ToLower(name); strings.Contains(rest, token) {
			rest = strings.ReplaceAll(rest, token, " ")
			if id != authorID {
				mentioned = append(mentioned, id)
			}
		}
	}
	for _, id := range mentioned {
		s.wsHub.SendToUser(id, websocket.EventNotification, map[string]interface{}{
			"conversation_id": conversationID, "title": author + " mencionou você", "content": content,
		})
	}
}

// conversationVisibilityFilter restricts conversations "c" to what the user in
// argument argIdx may open. Managers get no filter.
func conversationVisibilityFilter(role string, argIdx int) string {
	return " AND " + middleware.ConversationVisibilitySQL(role, "c", argIdx)
}

// UnreadCounts feeds the badges of the conversation tabs, counting only what
// each tab would list for this user.
func (s *MessageService) UnreadCounts(companyID, userID, role string) (mine, unassigned, all int, err error) {
	restricted := middleware.RestrictedConversations(role)
	filter := ""
	if restricted {
		filter = conversationVisibilityFilter(role, 2)
	}
	// An attendant's "unassigned" tab leaves out the team queues.
	unassignedOnly := "c.assigned_to IS NULL"
	if restricted && role != "supervisor" {
		unassignedOnly += " AND c.team_id IS NULL"
	}
	err = s.db.QueryRow(`
		SELECT COALESCE(SUM(c.unread_count) FILTER (WHERE c.assigned_to = $2), 0),
		       COALESCE(SUM(c.unread_count) FILTER (WHERE `+unassignedOnly+`), 0),
		       COALESCE(SUM(c.unread_count), 0)
		FROM conversations c
		WHERE c.company_id = $1 AND c.status IN ('open', 'in_progress', 'pending')`+filter,
		companyID, userID).Scan(&mine, &unassigned, &all)
	return mine, unassigned, all, err
}

// GetConversations returns conversations for a company
// protocolPattern is what ConversationProtocol produces.
var protocolPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}$`)

// EscapeLike makes the LIKE wildcards of a typed search literal.
func EscapeLike(term string) string {
	return strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(term)
}

func (s *MessageService) GetConversations(companyID string, status string, assignedTo string, teamID string, channelID string, unassigned bool, limit, offset int, conversationIDs ...string) ([]models.Conversation, error) {
	if limit == 0 {
		limit = 50
	}

	query := `
		SELECT c.id, c.company_id, c.contact_id, c.channel_id, c.assigned_to, c.team_id,
			   COALESCE(c.status, 'open'), COALESCE(c.priority, 'normal'), c.subject, c.last_message_at, c.last_message_preview,
			   COALESCE(c.unread_count, 0), COALESCE(c.created_at, NOW()), COALESCE(c.updated_at, NOW()),
			   co.name as contact_name, co.phone as contact_phone, co.avatar_url as contact_avatar_url,
			   COALESCE(c.customer_company_id, co.customer_company_id) as customer_company_id,
			   cc.name as customer_company_name,
			   co.glpi_cnpj as glpi_cnpj, co.glpi_entity_name as glpi_entity_name,
			   c.first_response_due_at, c.resolution_due_at, c.first_response_at, c.resolved_at,
			   u.name as assigned_to_name, t.name as team_name, ch.name as channel_name, ch.type as channel_type
		FROM conversations c
		LEFT JOIN contacts co ON c.contact_id = co.id
		LEFT JOIN customer_companies cc ON COALESCE(c.customer_company_id, co.customer_company_id) = cc.id
		LEFT JOIN users u ON c.assigned_to = u.id
		LEFT JOIN teams t ON c.team_id = t.id
		LEFT JOIN channels ch ON c.channel_id = ch.id
		WHERE c.company_id = $1
	`
	args := []interface{}{companyID}
	argIdx := 2

	if len(conversationIDs) > 0 && conversationIDs[0] != "" {
		query += fmt.Sprintf(" AND c.id = $%d", argIdx)
		args = append(args, conversationIDs[0])
		argIdx++
	}
	if len(conversationIDs) > 1 && conversationIDs[1] != "" {
		query += fmt.Sprintf(" AND c.contact_id = $%d", argIdx)
		args = append(args, conversationIDs[1])
		argIdx++
	}
	if len(conversationIDs) > 4 {
		if searchTerm := strings.TrimSpace(conversationIDs[4]); searchTerm != "" {
			// Escape the LIKE wildcards so searching for "%" or "_" looks for
			// those characters instead of matching every conversation.
			escaped := EscapeLike(searchTerm)
			match := fmt.Sprintf("co.name ILIKE $%d OR co.phone ILIKE $%d OR c.last_message_preview ILIKE $%d", argIdx, argIdx, argIdx)
			args = append(args, "%"+escaped+"%")
			argIdx++
			if phones := PhoneSearchPatterns(searchTerm); len(phones) > 0 {
				match += fmt.Sprintf(" OR co.phone LIKE ANY($%d)", argIdx)
				args = append(args, pq.Array(phones))
				argIdx++
			}
			if protocol := strings.TrimPrefix(searchTerm, "#"); protocolPattern.MatchString(protocol) {
				match += fmt.Sprintf(" OR c.id::text LIKE $%d", argIdx)
				args = append(args, strings.ToLower(protocol)+"%")
				argIdx++
			}
			query += " AND (" + match + ")"
		}
	}
	if len(conversationIDs) > 5 && conversationIDs[5] != "" {
		query += fmt.Sprintf(` AND EXISTS (
			SELECT 1 FROM users me
			JOIN messages m ON m.conversation_id = c.id AND m.sender_type <> 'contact'
			-- Longer names that begin like mine are taken out first: "@Ana
			-- Paula" does not call "Ana".
			CROSS JOIN LATERAL (
				SELECT regexp_replace(LOWER(m.content), COALESCE((
					SELECT string_agg('@' || regexp_replace(LOWER(other.name), '([][\\.^$*+?(){}|-])', '\\\1', 'g'), '|' ORDER BY LENGTH(other.name) DESC)
					FROM users other
					WHERE other.company_id = me.company_id AND LENGTH(other.name) > LENGTH(me.name)
					  AND LEFT(LOWER(other.name), LENGTH(me.name)) = LOWER(me.name)
				), '(?!)'), ' ', 'g') AS content
			) note
			WHERE me.id = $%d AND m.content LIKE '%%@%%' AND (
				POSITION('@' || LOWER(me.name) IN note.content) > 0
				OR POSITION('@' || LOWER(split_part(me.email, '@', 1)) IN note.content) > 0
			)
		)`, argIdx)
		args = append(args, conversationIDs[5])
		argIdx++
	}
	visibilityUserID := ""
	visibilityRole := ""
	if len(conversationIDs) > 2 {
		visibilityUserID = conversationIDs[2]
	}
	if len(conversationIDs) > 3 {
		visibilityRole = conversationIDs[3]
	}
	if visibilityUserID != "" {
		query += conversationVisibilityFilter(visibilityRole, argIdx)
		args = append(args, visibilityUserID)
		argIdx++
	}

	if status != "" {
		// Support comma-separated status values
		if strings.Contains(status, ",") {
			statuses := strings.Split(status, ",")
			placeholders := []string{}
			for _, s := range statuses {
				placeholders = append(placeholders, fmt.Sprintf("$%d", argIdx))
				args = append(args, strings.TrimSpace(s))
				argIdx++
			}
			query += " AND c.status IN (" + strings.Join(placeholders, ",") + ")"
		} else {
			query += fmt.Sprintf(" AND c.status = $%d", argIdx)
			args = append(args, status)
			argIdx++
		}
	}

	if assignedTo != "" {
		query += fmt.Sprintf(" AND c.assigned_to = $%d", argIdx)
		args = append(args, assignedTo)
		argIdx++
	}

	if unassigned {
		query += " AND c.assigned_to IS NULL"
		if visibilityUserID != "" && visibilityRole != "supervisor" {
			query += " AND c.team_id IS NULL"
		}
	}

	if teamID != "" {
		query += fmt.Sprintf(" AND c.team_id = $%d", argIdx)
		args = append(args, teamID)
		argIdx++
	}

	if channelID != "" {
		query += fmt.Sprintf(" AND c.channel_id = $%d", argIdx)
		args = append(args, channelID)
		argIdx++
	}

	query += " ORDER BY c.last_message_at DESC NULLS LAST, c.id"
	query += fmt.Sprintf(" LIMIT $%d OFFSET $%d", argIdx, argIdx+1)
	args = append(args, limit, offset)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch conversations: %w", err)
	}
	defer rows.Close()

	var conversations []models.Conversation
	for rows.Next() {
		var conv models.Conversation
		err := rows.Scan(
			&conv.ID, &conv.CompanyID, &conv.ContactID, &conv.ChannelID, &conv.AssignedTo,
			&conv.TeamID, &conv.Status, &conv.Priority, &conv.Subject, &conv.LastMessageAt,
			&conv.LastMessagePreview, &conv.UnreadCount, &conv.CreatedAt, &conv.UpdatedAt,
			&conv.ContactName, &conv.ContactPhone, &conv.ContactAvatarURL,
			&conv.CustomerCompanyID, &conv.CustomerCompanyName,
			&conv.GLPICNPJ, &conv.GLPIEntityName,
			&conv.FirstResponseDueAt, &conv.ResolutionDueAt, &conv.FirstResponseAt, &conv.ResolvedAt,
			&conv.AssignedToName, &conv.TeamName, &conv.ChannelName, &conv.ChannelType,
		)
		if err != nil {
			continue
		}
		conversations = append(conversations, conv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read conversations: %w", err)
	}

	return conversations, nil
}

func (s *MessageService) GetConversationByID(companyID, conversationID string) (*models.Conversation, error) {
	conversations, err := s.GetConversations(companyID, "", "", "", "", false, 1, 0, conversationID)
	if err != nil {
		return nil, err
	}
	if len(conversations) == 0 {
		return nil, sql.ErrNoRows
	}
	return &conversations[0], nil
}

// AutoAssignIfUnassigned links the sending attendant to the conversation, but only
// when it has no attendant linked yet (assigned_to IS NULL). It never reassigns a
// conversation that already belongs to someone.
func (s *MessageService) AutoAssignIfUnassigned(conversationID, userID, companyID string) error {
	res, err := s.db.Exec(`
		UPDATE conversations
		SET assigned_to = $1, status = CASE WHEN status = 'open' THEN 'in_progress' ELSE status END, updated_at = NOW()
		WHERE id = $2 AND company_id = $3 AND assigned_to IS NULL
	`, userID, conversationID, companyID)
	if err != nil {
		return fmt.Errorf("failed to auto-assign conversation: %w", err)
	}

	rows, _ := res.RowsAffected()
	if rows > 0 {
		s.publishConversationState(companyID, conversationID)
	}

	return nil
}

var (
	errInactiveTarget = errors.New("O atendente escolhido não existe ou está desativado")
	// ErrAlreadyResolved means there was nothing left to close.
	ErrAlreadyResolved = errors.New("A conversa já estava resolvida")
)

// UnassignConversation puts the conversation back in the queue. A resolved one
// stays resolved.
func (s *MessageService) UnassignConversation(conversationID, companyID string) error {
	if _, err := s.db.Exec(`
		UPDATE conversations SET assigned_to = NULL,
			status = CASE WHEN status = 'resolved' THEN status ELSE 'open' END, updated_at = NOW()
		WHERE id = $1 AND company_id = $2
	`, conversationID, companyID); err != nil {
		return err
	}
	s.publishConversationState(companyID, conversationID)
	return nil
}

// ReleaseUserConversations returns a deactivated user's open conversations to
// the queue, so the customers are not left waiting for someone who is gone.
func (s *MessageService) ReleaseUserConversations(userID string) error {
	released, err := ReleaseConversationsOf(s.db, userID)
	if err != nil {
		return err
	}
	s.AnnounceReleased(released)
	return nil
}

// ReleaseConversationsOf unassigns the user's open conversations and returns
// the id and company of each, to be announced once the change is final.
func ReleaseConversationsOf(q interface {
	Query(query string, args ...interface{}) (*sql.Rows, error)
}, userID string) ([][2]string, error) {
	rows, err := q.Query(`
		UPDATE conversations SET assigned_to = NULL, status = 'open', updated_at = NOW()
		WHERE assigned_to = $1 AND status <> 'resolved'
		RETURNING id, company_id
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	released := [][2]string{}
	for rows.Next() {
		var item [2]string
		if err := rows.Scan(&item[0], &item[1]); err != nil {
			return nil, err
		}
		released = append(released, item)
	}
	return released, rows.Err()
}

// AnnounceReleased shows the conversations as waiting and hands them to
// somebody else, following the team's rule.
func (s *MessageService) AnnounceReleased(released [][2]string) {
	for _, item := range released {
		s.publishConversationState(item[1], item[0])
		distributeConversation(s.db, s.wsHub, item[1], item[0])
	}
}

// AnnounceSentMessage shows an already stored text message in the list and on
// the open screens.
func (s *MessageService) AnnounceSentMessage(companyID, conversationID, messageID, userID, content string) {
	preview := truncatePreview(content, 100)
	if _, err := s.db.Exec(`
		UPDATE conversations SET last_message_at = NOW(), last_message_preview = $1, updated_at = NOW()
		WHERE id = $2 AND company_id = $3
	`, preview, conversationID, companyID); err != nil {
		log.Printf("[MESSAGE] failed to update conversation %s preview: %v", conversationID, err)
	}
	s.wsHub.BroadcastToCompany(companyID, websocket.EventNewMessage, map[string]interface{}{
		"id": messageID, "conversation_id": conversationID, "sender_type": "user", "sender_id": userID,
		"content": content, "message_type": "text", "status": "sent", "created_at": time.Now(),
	})
}

// MarkFirstResponse records when the customer first got an answer.
func (s *MessageService) MarkFirstResponse(conversationID, companyID string) {
	if _, err := s.db.Exec(`
		UPDATE conversations SET first_response_at = COALESCE(first_response_at, NOW())
		WHERE id = $1 AND company_id = $2
	`, conversationID, companyID); err != nil {
		log.Printf("[MESSAGE] failed to update first_response_at for conversation %s: %v", conversationID, err)
	}
}

// AssignConversation assigns a conversation to a user
// ErrConversationTaken means someone else assumed the conversation first.
type ErrConversationTaken struct{ By string }

func (e ErrConversationTaken) Error() string {
	return "Esta conversa já foi assumida por " + e.By + "."
}

func (s *MessageService) AssignConversation(conversationID, userID, companyID string) error {
	return s.assignConversation(conversationID, userID, companyID, false)
}

// TakeConversation assigns the conversation to the person taking it, unless
// someone else did it first: two attendants clicking together were both told
// it was theirs, and only the last one kept it.
func (s *MessageService) TakeConversation(conversationID, userID, companyID string) error {
	return s.assignConversation(conversationID, userID, companyID, true)
}

func (s *MessageService) assignConversation(conversationID, userID, companyID string, onlyIfFree bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if onlyIfFree {
		var owner sql.NullString
		var ownerName string
		err := tx.QueryRow(`
			SELECT conv.assigned_to::text, COALESCE(u.name, 'outra pessoa')
			FROM conversations conv LEFT JOIN users u ON u.id = conv.assigned_to
			WHERE conv.id = $1 AND conv.company_id = $2
			FOR UPDATE OF conv
		`, conversationID, companyID).Scan(&owner, &ownerName)
		if err != nil {
			return err
		}
		if owner.Valid && owner.String != userID {
			return ErrConversationTaken{By: ownerName}
		}
	}

	var sameCompany bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE id = $1 AND company_id = $2 AND COALESCE(is_active, true))`, userID, companyID).Scan(&sameCompany); err != nil {
		return err
	} else if !sameCompany {
		return errInactiveTarget
	}

	if err := refuseSecondOpenConversation(tx, conversationID, companyID); err != nil {
		return err
	}
	_, err = tx.Exec(`
		UPDATE conversations SET assigned_to = $1, status = 'in_progress', resolved_at = NULL, updated_at = NOW()
		WHERE id = $2 AND company_id = $3
	`, userID, conversationID, companyID)
	if err != nil {
		return fmt.Errorf("failed to assign conversation: %w", err)
	}
	if err := pauseConversationAutomationState(tx, conversationID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	s.publishConversationState(companyID, conversationID)

	return nil
}

// TransferConversation transfers a conversation to another user or team
func (s *MessageService) TransferConversation(conversationID, companyID string, toUserID *string, toTeamID *string, clearTeam bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	shouldPauseAutomation := false

	if toUserID != nil {
		// The conversation is scoped by company, but the destination was not:
		// a request could hand its own conversation to a user belonging to a
		// different tenant, who would then see it in their inbox.
		var sameCompany bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE id = $1 AND company_id = $2 AND COALESCE(is_active, true))`, *toUserID, companyID).Scan(&sameCompany); err != nil {
			return err
		} else if !sameCompany {
			return errInactiveTarget
		}
		if err := refuseSecondOpenConversation(tx, conversationID, companyID); err != nil {
			return err
		}

		result, err := tx.Exec(`
			UPDATE conversations SET assigned_to = $1, status = 'in_progress', resolved_at = NULL, updated_at = NOW()
			WHERE id = $2 AND company_id = $3
		`, *toUserID, conversationID, companyID)
		if err != nil {
			return err
		}
		// Without this a transfer of a conversation that doesn't exist (or
		// belongs to someone else) updated nothing and still reported success.
		if affected, err := result.RowsAffected(); err == nil && affected == 0 {
			return fmt.Errorf("conversa não encontrada")
		}
		shouldPauseAutomation = true
	}

	if toTeamID != nil {
		var sameCompany bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM teams WHERE id = $1 AND company_id = $2)`, *toTeamID, companyID).Scan(&sameCompany); err != nil {
			return err
		} else if !sameCompany {
			return fmt.Errorf("time de destino não encontrado")
		}
		if err := refuseSecondOpenConversation(tx, conversationID, companyID); err != nil {
			return err
		}

		// A finished conversation goes back to the queue, otherwise the team
		// would never see it.
		result, err := tx.Exec(`
			UPDATE conversations SET team_id = $1, updated_at = NOW(),
				assigned_to = CASE WHEN status = 'resolved' THEN NULL ELSE assigned_to END,
				resolved_at = CASE WHEN status = 'resolved' THEN NULL ELSE resolved_at END,
				status = CASE WHEN status = 'resolved' THEN 'open' ELSE status END
			WHERE id = $2 AND company_id = $3
		`, *toTeamID, conversationID, companyID)
		if err != nil {
			return err
		}
		if affected, err := result.RowsAffected(); err == nil && affected == 0 {
			return fmt.Errorf("conversa não encontrada")
		}
		shouldPauseAutomation = true
	}

	if clearTeam {
		_, err := tx.Exec(`
			UPDATE conversations SET team_id = NULL, updated_at = NOW()
			WHERE id = $1 AND company_id = $2
		`, conversationID, companyID)
		if err != nil {
			return err
		}
	}

	if shouldPauseAutomation {
		if err := pauseConversationAutomationState(tx, conversationID); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	// After the commit, so clients never see a transfer that was rolled back.
	s.publishConversationState(companyID, conversationID)
	if toTeamID != nil && toUserID == nil {
		distributeConversation(s.db, s.wsHub, companyID, conversationID)
	}
	return nil
}

// publishConversationState broadcasts the conversation's current assignment
// and status, names included.
//
// The old events carried only ids (assigned_to, team_id), but the contact
// panel and the list show names, and the page never listened for the event at
// all — so after a transfer both kept showing the previous attendant or team
// until a full reload. Reading the row back means every caller sends the same
// complete picture instead of each hand-building a partial one.
func (s *MessageService) publishConversationState(companyID, conversationID string) {
	publishConversationState(s.db, s.wsHub, companyID, conversationID)
}

// publishConversationState is shared with the bot engine, whose transfer and
// close blocks write to the conversation directly.
func publishConversationState(db *sql.DB, hub *websocket.Hub, companyID, conversationID string) {
	if hub == nil {
		return
	}
	var status string
	var assignedTo, assignedName, teamID, teamName sql.NullString
	err := db.QueryRow(`
		SELECT COALESCE(c.status, 'open'), c.assigned_to::text, u.name, c.team_id::text, t.name
		FROM conversations c
		LEFT JOIN users u ON u.id = c.assigned_to
		LEFT JOIN teams t ON t.id = c.team_id
		WHERE c.id = $1 AND c.company_id = $2
	`, conversationID, companyID).Scan(&status, &assignedTo, &assignedName, &teamID, &teamName)
	if err != nil {
		log.Printf("[MESSAGE] failed to read conversation %s state for broadcast: %v", conversationID, err)
		return
	}

	nullable := func(value sql.NullString) interface{} {
		if value.Valid {
			return value.String
		}
		return nil
	}
	hub.BroadcastToCompany(companyID, websocket.EventConversationUpdate, map[string]interface{}{
		"id":                 conversationID,
		"status":             status,
		"assigned_to":        nullable(assignedTo),
		"assigned_to_name":   nullable(assignedName),
		"team_id":            nullable(teamID),
		"team_name":          nullable(teamName),
	})
}

// CloseConversation marks a conversation as resolved. The team is kept: it is
// what lets the supervisor see the finished conversation, and without it any
// attendant of the company could open it.
func (s *MessageService) CloseConversation(conversationID, companyID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	result, err := tx.Exec(`
		UPDATE conversations
		SET status = 'resolved',
			resolved_at = NOW(),
			assigned_to = NULL,
			updated_at = NOW()
		WHERE id = $1 AND company_id = $2 AND status <> 'resolved'
	`, conversationID, companyID)
	if err != nil {
		return err
	}
	if closed, err := result.RowsAffected(); err == nil && closed == 0 {
		return ErrAlreadyResolved
	}

	if err := clearConversationAutomationState(tx, conversationID); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	s.publishConversationState(companyID, conversationID)
	return nil
}

// ErrOtherConversationOpen refuses to reopen an old conversation while the
// contact already has a newer one: the next message would land in only one of
// them. E-mail is different, each subject is a conversation of its own.
var ErrOtherConversationOpen = errors.New("Este contato já tem outra conversa aberta neste canal. Continue o atendimento por ela")

// ReopenConversation reopens a resolved conversation
func (s *MessageService) ReopenConversation(conversationID, companyID string) error {
	if err := refuseSecondOpenConversation(s.db, conversationID, companyID); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		UPDATE conversations SET status = CASE WHEN assigned_to IS NULL THEN 'open' ELSE 'in_progress' END,
			resolved_at = NULL, updated_at = NOW()
		WHERE id = $1 AND company_id = $2 AND status = 'resolved'
	`, conversationID, companyID); err != nil {
		return err
	}
	s.publishConversationState(companyID, conversationID)
	return nil
}

// refuseSecondOpenConversation stops a resolved conversation from going back
// into service while the contact is being served in another one.
func refuseSecondOpenConversation(q interface {
	QueryRow(query string, args ...interface{}) *sql.Row
}, conversationID, companyID string) error {
	var otherOpen bool
	if err := q.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM conversations old
			JOIN conversations other ON other.company_id = old.company_id AND other.contact_id = old.contact_id
				AND other.channel_id IS NOT DISTINCT FROM old.channel_id AND other.id <> old.id
			LEFT JOIN channels ch ON ch.id = old.channel_id
			WHERE old.id = $1 AND old.company_id = $2 AND old.status = 'resolved' AND other.status <> 'resolved' AND COALESCE(ch.type, '') <> 'email'
		)
	`, conversationID, companyID).Scan(&otherOpen); err != nil {
		return err
	}
	if otherOpen {
		return ErrOtherConversationOpen
	}
	return nil
}

// ReopenToReply puts a resolved conversation back in service before an
// attendant writes to the customer in it. Sending used to leave it resolved,
// out of every list, while the customer's answer opened another one.
func (s *MessageService) ReopenToReply(conversationID, companyID string) error {
	var status string
	if err := s.db.QueryRow("SELECT COALESCE(status, 'open') FROM conversations WHERE id = $1 AND company_id = $2", conversationID, companyID).Scan(&status); err != nil {
		return err
	}
	if status != "resolved" {
		return nil
	}
	return s.ReopenConversation(conversationID, companyID)
}

func (s *MessageService) PauseAutomationForConversation(conversationID string) error {
	return pauseConversationAutomationState(s.db, conversationID)
}

func clearConversationAutomationState(exec interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
}, conversationID string) error {
	if _, err := exec.Exec(`
		DELETE FROM glpi_flow_states gfs
		USING conversations closed_conv, conversations state_conv
		WHERE closed_conv.id = $1
			AND state_conv.id = gfs.conversation_id
			AND state_conv.company_id = closed_conv.company_id
			AND state_conv.contact_id = closed_conv.contact_id
	`, conversationID); err != nil {
		return err
	}
	if _, err := exec.Exec(`
		UPDATE bot_executions
		SET status = 'completed',
			completed_at = COALESCE(completed_at, NOW()),
			context = COALESCE(context, '{}'::jsonb) || jsonb_build_object('closed_conversation_id', $1::text, 'closed_at', NOW()::text)
		WHERE conversation_id = $1
			AND status IN ('running', 'waiting', 'external_wait', 'paused')
	`, conversationID); err != nil {
		return err
	}
	_, err := exec.Exec(`
		UPDATE bot_executions be
		SET status = 'completed',
			completed_at = COALESCE(be.completed_at, NOW()),
			context = COALESCE(be.context, '{}'::jsonb) || jsonb_build_object('closed_contact_conversation_id', $1::text, 'closed_at', NOW()::text)
		FROM conversations closed_conv, conversations exec_conv
		WHERE closed_conv.id = $1
			AND exec_conv.id = be.conversation_id
			AND exec_conv.company_id = closed_conv.company_id
			AND exec_conv.contact_id = closed_conv.contact_id
			AND be.status IN ('running', 'waiting', 'external_wait', 'paused')
	`, conversationID)
	return err
}

func pauseConversationAutomationState(exec interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
}, conversationID string) error {
	if _, err := exec.Exec(`
		DELETE FROM glpi_flow_states gfs
		USING conversations active_conv, conversations state_conv
		WHERE active_conv.id = $1
			AND state_conv.id = gfs.conversation_id
			AND state_conv.company_id = active_conv.company_id
			AND state_conv.contact_id = active_conv.contact_id
	`, conversationID); err != nil {
		return err
	}
	_, err := exec.Exec(`
		UPDATE bot_executions be
		SET status = 'paused',
			context = COALESCE(be.context, '{}'::jsonb) || jsonb_build_object('paused_by_human_conversation_id', $1::text, 'paused_at', NOW()::text)
		FROM conversations active_conv, conversations exec_conv
		WHERE active_conv.id = $1
			AND exec_conv.id = be.conversation_id
			AND exec_conv.company_id = active_conv.company_id
			AND exec_conv.contact_id = active_conv.contact_id
			AND be.status IN ('running', 'waiting', 'external_wait')
	`, conversationID)
	return err
}
