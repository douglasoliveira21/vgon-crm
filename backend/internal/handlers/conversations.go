package handlers

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/evocrm/backend/internal/middleware"
	"github.com/evocrm/backend/internal/safe"
	"github.com/evocrm/backend/internal/services"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

// publicBaseURL extracts just the scheme+host from EVOLUTION_WEBHOOK_URL, so
// media links built for Evolution API to download point at "https://host/
// uploads/..." instead of accidentally nesting the webhook path in front of
// it. strings.TrimSuffix(webhookURL, "/api/webhooks/evolution") used to do
// this by cutting a fixed suffix off the string — silently a no-op if the
// configured URL has so much as a trailing slash, leaving the full webhook
// path glued onto the media URL and producing a link Evolution API can never
// fetch (a 401/404 "link inválido", not a signature problem).
func publicBaseURL(webhookURL string) string {
	parsed, err := url.Parse(webhookURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		// Fall back to the previous best-effort behavior rather than
		// producing an empty base URL.
		return strings.TrimSuffix(webhookURL, "/api/webhooks/evolution")
	}
	return parsed.Scheme + "://" + parsed.Host
}

var outgoingURLPattern = regexp.MustCompile(`(^|[\s(])((?:www\.|(?:[a-zA-Z0-9-]+\.)+[a-zA-Z]{2,})[^\s<>"']*)`)

func normalizeOutgoingWhatsAppLinks(message string) string {
	return outgoingURLPattern.ReplaceAllStringFunc(message, func(match string) string {
		prefix := ""
		url := match
		if len(match) > 0 && (match[0] == ' ' || match[0] == '\n' || match[0] == '\t' || match[0] == '(') {
			prefix = match[:1]
			url = match[1:]
		}
		if strings.Contains(url, "@") || strings.HasPrefix(strings.ToLower(url), "http://") || strings.HasPrefix(strings.ToLower(url), "https://") {
			return match
		}
		return prefix + "https://" + url
	})
}

// pageLimits reads limit and offset; the database refuses negative ones.
func pageLimits(c *fiber.Ctx) (limit, offset int) {
	if limit = c.QueryInt("limit", 50); limit <= 0 {
		limit = 50
	}
	if offset = c.QueryInt("offset", 0); offset < 0 {
		offset = 0
	}
	return limit, offset
}

// GET /api/conversations/counts - Lightweight endpoint for tab unread counts
func GetConversationCounts(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)

		roleSlug, _ := c.Locals("role_slug").(string)
		mineUnread, unassignedUnread, allUnread, err := svc.Message.UnreadCounts(companyID, userID, roleSlug)
		if err != nil {
			log.Printf("[CONVERSATIONS] failed to count unread for user %s: %v", userID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível contar as conversas"})
		}

		return c.JSON(fiber.Map{
			"mine":       mineUnread,
			"unassigned": unassignedUnread,
			"all":        allUnread,
		})
	}
}

func StartConversation(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)

		var body struct {
			Phone     string `json:"phone"`
			Message   string `json:"message"`
			ChannelID string `json:"channel_id"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		if body.Phone == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o telefone"})
		}
		// Normalize the same way incoming WhatsApp webhooks do — otherwise a
		// conversation started manually here and the contact's real WhatsApp
		// JID (which may include/omit the "55" country code or the "nono
		// dígito") match by raw string and end up as two different contacts,
		// splitting the conversation: replies land in one, sent messages in
		// the other.
		body.Phone = services.NormalizeEvolutionPhone(body.Phone)
		if !services.ValidPhone(body.Phone) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": services.ErrInvalidPhone.Error()})
		}
		roleSlug, _ := c.Locals("role_slug").(string)

		var err error
		channelID := body.ChannelID
		if channelID != "" {
			err = svc.DB.QueryRow(`
				SELECT ch.id
				FROM channels ch
				JOIN whatsapp_instances wi ON wi.channel_id = ch.id AND wi.company_id = ch.company_id
				WHERE ch.id = $1
				  AND ch.company_id = $2
				  AND ch.type = 'whatsapp'
				  AND ch.status = 'connected'
				  AND wi.status = 'connected'
				  AND COALESCE(ch.is_active, true) = true
				LIMIT 1
			`, channelID, companyID).Scan(&channelID)
			if err != nil {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Canal de WhatsApp invalido ou desconectado"})
			}
		} else {
			err = svc.DB.QueryRow(`
				SELECT ch.id
				FROM channels ch
				JOIN whatsapp_instances wi ON wi.channel_id = ch.id AND wi.company_id = ch.company_id
				WHERE ch.company_id = $1
				  AND ch.type = 'whatsapp'
				  AND ch.status = 'connected'
				  AND wi.status = 'connected'
				  AND COALESCE(ch.is_active, true) = true
				ORDER BY ch.created_at ASC
				LIMIT 1
			`, companyID).Scan(&channelID)
			if err != nil {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Nenhum canal de WhatsApp conectado encontrado"})
			}
		}

		// Find or create contact
		contactID, found := services.FindContactIDByPhone(svc.DB, companyID, body.Phone)
		if !found {
			contactID = uuid.New().String()
			if _, err := svc.DB.Exec("INSERT INTO contacts (id, company_id, name, phone, origin) VALUES ($1, $2, $3, $4, 'manual')", contactID, companyID, body.Phone, body.Phone); err != nil {
				log.Printf("[CONVERSATIONS] failed to create contact for company %s phone %s: %v", companyID, body.Phone, err)
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to create contact"})
			}
		} else {
			// Check if contact is blocked
			var isBlocked bool
			svc.DB.QueryRow("SELECT COALESCE(is_blocked, false) FROM contacts WHERE id = $1", contactID).Scan(&isBlocked)
			if isBlocked {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Este contato está bloqueado"})
			}
		}

		// Find or create conversation
		var conversationID string
		err = svc.DB.QueryRow(`
			SELECT id
			FROM conversations
			WHERE company_id = $1
			  AND contact_id = $2
			  AND channel_id = $3
			  AND status != 'resolved'
			ORDER BY created_at DESC
			LIMIT 1
		`, companyID, contactID, channelID).Scan(&conversationID)
		if err != nil {
			conversationID = uuid.New().String()
			// Kept in the supervisor's team, which is what still shows them
			// the conversation after it is resolved.
			supervisedTeam := ""
			if roleSlug == "supervisor" {
				_ = svc.DB.QueryRow(`
					SELECT t.id FROM team_users tu JOIN teams t ON t.id = tu.team_id
					WHERE tu.user_id = $1 AND t.company_id = $2 AND COALESCE(tu.is_supervisor, false)
					ORDER BY t.created_at LIMIT 1
				`, userID, companyID).Scan(&supervisedTeam)
			}
			if _, err := svc.DB.Exec("INSERT INTO conversations (id, company_id, contact_id, channel_id, assigned_to, status, last_message_at, customer_company_id, team_id) VALUES ($1, $2, $3, $4, $5, 'in_progress', NOW(), (SELECT customer_company_id FROM contacts WHERE id = $3), NULLIF($6, '')::uuid)",
				conversationID, companyID, contactID, channelID, userID, supervisedTeam); err != nil {
				log.Printf("[CONVERSATIONS] failed to create conversation for company %s contact %s: %v", companyID, contactID, err)
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to create conversation"})
			}
			services.ApplyConversationSLA(svc.DB, companyID, conversationID)
		} else if !middleware.CheckConversationAccess(svc.DB, conversationID, companyID, userID, roleSlug) {
			owner := "outro time"
			_ = svc.DB.QueryRow(`SELECT u.name FROM conversations c JOIN users u ON u.id = c.assigned_to WHERE c.id = $1`, conversationID).Scan(&owner)
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "Este contato já está em atendimento com " + owner})
		} else if err := svc.Message.AutoAssignIfUnassigned(conversationID, userID, companyID); err != nil {
			log.Printf("[CONVERSATIONS] failed to auto-assign conversation %s: %v", conversationID, err)
		}
		// An attendant is taking over; the bot would talk over them.
		if err := svc.Message.PauseAutomationForConversation(conversationID); err != nil {
			log.Printf("[CONVERSATIONS] failed to pause automation of conversation %s: %v", conversationID, err)
		}

		// If message provided, send it
		if body.Message != "" {
			// Get instance for sending
			var phone, instanceName string
			lookupErr := svc.DB.QueryRow(`
				SELECT co.phone, wi.instance_name
				FROM conversations conv
				JOIN contacts co ON conv.contact_id = co.id
				JOIN channels ch ON conv.channel_id = ch.id
				JOIN whatsapp_instances wi ON wi.channel_id = ch.id
				WHERE conv.id = $1 AND conv.company_id = $2
			`, conversationID, companyID).Scan(&phone, &instanceName)

			// Silently skipping here dropped the attendant's first message
			// while still reporting the conversation as started.
			if lookupErr != nil || phone == "" || instanceName == "" {
				log.Printf("[CONVERSATIONS] cannot send first message on conversation %s: channel lookup failed (err=%v phoneMissing=%t instanceMissing=%t)",
					conversationID, lookupErr, phone == "", instanceName == "")
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
					"error":           "Conversa criada, mas o canal de WhatsApp está indisponível para enviar a mensagem",
					"conversation_id": conversationID,
					"contact_id":      contactID,
				})
			}

			externalID, sendErr := svc.Evolution.SendTextMessage(instanceName, phone, normalizeOutgoingWhatsAppLinks(body.Message))
			msgID := uuid.New().String()
			status := "sent"
			if sendErr != nil {
				status = "failed"
			}
			if _, err := svc.DB.Exec(`INSERT INTO messages (id, conversation_id, company_id, sender_type, sender_id, content, message_type, external_id, status) VALUES ($1, $2, $3, 'user', $4, $5, 'text', $6, $7)`,
				msgID, conversationID, companyID, userID, body.Message, externalID, status); err != nil {
				log.Printf("[CONVERSATIONS] failed to save message for conversation %s: %v", conversationID, err)
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to save message"})
			}
			if sendErr != nil {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": sendErr.Error()})
			}
			svc.Message.MarkFirstResponse(conversationID, companyID)
			svc.Message.AnnounceSentMessage(companyID, conversationID, msgID, userID, body.Message)
		}

		return c.JSON(fiber.Map{"conversation_id": conversationID, "contact_id": contactID})
	}
}

func GetConversations(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)
		roleSlug, _ := c.Locals("role_slug").(string)
		status := c.Query("status")
		teamID := c.Query("team_id")
		channelID := c.Query("channel")
		contactID := c.Query("contact_id")
		assignedTo := c.Query("assigned_to")
		unassigned := c.Query("unassigned")
		limit, offset := pageLimits(c)

		visibilityUserID := ""
		visibilityRole := ""
		if middleware.RestrictedConversations(roleSlug) {
			visibilityUserID = userID
			visibilityRole = roleSlug
		}
		mentionedUserID := ""
		if c.Query("mentions") == "true" {
			mentionedUserID = userID
		}
		conversations, err := svc.Message.GetConversations(companyID, status, assignedTo, teamID, channelID, unassigned == "true", limit, offset, "", contactID, visibilityUserID, visibilityRole, c.Query("search"), mentionedUserID)
		if err != nil {
			log.Printf("[CONVERSATIONS] failed to list conversations for company %s: %v", companyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"conversations": conversations})
	}
}

func GetMyConversations(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)
		limit, offset := pageLimits(c)

		roleSlug, _ := c.Locals("role_slug").(string)
		visibilityUserID := ""
		if middleware.RestrictedConversations(roleSlug) {
			visibilityUserID = userID
		}
		conversations, err := svc.Message.GetConversations(companyID, "", userID, "", "", false, limit, offset, "", "", visibilityUserID, roleSlug)
		if err != nil {
			log.Printf("[CONVERSATIONS] failed to list user conversations for company %s user %s: %v", companyID, userID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"conversations": conversations})
	}
}

func GetConversation(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		conversationID := c.Params("id")

		conversation, err := svc.Message.GetConversationByID(companyID, conversationID)
		if err != nil {
			if err == sql.ErrNoRows {
				return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Conversation not found"})
			}
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(conversation)
	}
}

func AssignConversation(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		conversationID := c.Params("id")

		var body struct {
			UserID string `json:"user_id"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		if body.UserID == "" {
			body.UserID = c.Locals("user_id").(string)
		}

		if err := svc.Message.AssignConversation(conversationID, body.UserID, companyID); errors.Is(err, services.ErrOtherConversationOpen) {
			return reopenError(c, err)
		} else if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"message": "Conversation assigned"})
	}
}

func UnassignConversation(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		conversationID := c.Params("id")

		if err := svc.Message.UnassignConversation(conversationID, companyID); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"message": "Conversation unassigned"})
	}
}

func TransferConversation(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		conversationID := c.Params("id")

		var body struct {
			UserID    *string `json:"user_id"`
			TeamID    *string `json:"team_id"`
			ClearTeam bool    `json:"clear_team"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		if err := svc.Message.TransferConversation(conversationID, companyID, body.UserID, body.TeamID, body.ClearTeam); errors.Is(err, services.ErrOtherConversationOpen) {
			return reopenError(c, err)
		} else if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}

		// The dashboard counts transfers from the audit log.
		logAuditEvent(svc.DB, c, "conversation.transfer", "conversation", conversationID, fiber.Map{
			"conversation_id": conversationID, "to_user_id": body.UserID, "to_team_id": body.TeamID,
		})

		return c.JSON(fiber.Map{"message": "Conversation transferred"})
	}
}

func CloseConversation(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		conversationID := c.Params("id")

		// Notify widget visitor BEFORE closing (ensures WS is still active)
		svc.WSHub.BroadcastToRoom("widget:"+conversationID, "conversation_closed", map[string]interface{}{
			"conversation_id": conversationID,
		})
		log.Printf("[WIDGET] Sent conversation_closed to widget:%s", conversationID)

		if err := svc.Message.CloseConversation(conversationID, companyID); errors.Is(err, services.ErrAlreadyResolved) {
			// Closing twice must not move the date nor send the farewell again.
			return c.JSON(fiber.Map{"message": "Conversation closed"})
		} else if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		// Fire any "conversation closed" bot flow (e.g. a farewell message).
		// Runs asynchronously so it never blocks the close response.
		safe.Go("bot-closed", func() { svc.Bot.TriggerConversationClosed(companyID, conversationID) })

		return c.JSON(fiber.Map{"message": "Conversation closed"})
	}
}

func LinkConversationCustomerCompany(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		conversationID := c.Params("id")
		var body struct {
			CustomerCompanyID *string `json:"customer_company_id"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		customerCompanyID := ""
		if body.CustomerCompanyID != nil {
			customerCompanyID = *body.CustomerCompanyID
		}
		if customerCompanyID != "" && !belongsToCompany(svc.DB, "customer_companies", customerCompanyID, companyID) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Empresa inválida"})
		}
		_, err := svc.DB.Exec(`
			UPDATE contacts SET customer_company_id = NULLIF($1, '')::uuid, updated_at = NOW()
			WHERE id = (SELECT contact_id FROM conversations WHERE id = $2 AND company_id = $3)
			  AND company_id = $3
		`, customerCompanyID, conversationID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		_, err = svc.DB.Exec(`
			UPDATE conversations SET customer_company_id = NULLIF($1, '')::uuid, updated_at = NOW()
			WHERE id = $2 AND company_id = $3
		`, customerCompanyID, conversationID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		services.ApplyConversationSLA(svc.DB, companyID, conversationID)
		return c.JSON(fiber.Map{"message": "Empresa vinculada"})
	}
}

func reopenError(c *fiber.Ctx, err error) error {
	status := fiber.StatusInternalServerError
	if errors.Is(err, services.ErrOtherConversationOpen) {
		status = fiber.StatusConflict
	} else if errors.Is(err, sql.ErrNoRows) {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Conversa não encontrada"})
	}
	return c.Status(status).JSON(fiber.Map{"error": err.Error()})
}

func ReopenConversation(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		conversationID := c.Params("id")

		if err := svc.Message.ReopenConversation(conversationID, companyID); err != nil {
			return reopenError(c, err)
		}

		return c.JSON(fiber.Map{"message": "Conversation reopened"})
	}
}

func MarkConversationRead(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		conversationID := c.Params("id")

		if _, err := svc.DB.Exec("UPDATE conversations SET unread_count = 0 WHERE id = $1 AND company_id = $2", conversationID, companyID); err != nil {
			log.Printf("[CONVERSATIONS] failed to mark conversation %s as read: %v", conversationID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to mark as read"})
		}

		return c.JSON(fiber.Map{"message": "Marked as read"})
	}
}

func MarkConversationUnread(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		conversationID := c.Params("id")

		// Set unread_count to 1 (mark as unread) — not the total historical count
		_, err := svc.DB.Exec(`
			UPDATE conversations
			SET unread_count = GREATEST(1, unread_count), updated_at = NOW()
			WHERE id = $1 AND company_id = $2
		`, conversationID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"message": "Marked as unread", "unread_count": 1})
	}
}

func GetConversationMessages(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		conversationID := c.Params("id")
		limit, offset := pageLimits(c)

		messages, err := svc.Message.GetConversationMessages(conversationID, companyID, limit, offset)
		if err != nil {
			log.Printf("[CONVERSATIONS] failed to list messages for conversation %s company %s: %v", conversationID, companyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		for index := range messages {
			if messages[index].MediaURL != nil && *messages[index].MediaURL != "" {
				signed := signedMediaPath(messages[index].ID, companyID, svc.Config.JWTSecret, time.Now().Add(5*time.Minute))
				messages[index].MediaURL = &signed
			}
		}

		return c.JSON(fiber.Map{"messages": messages})
	}
}

// RefreshMessageMediaURL issues a new signed link for one message's media.
//
// Media links are deliberately short-lived (minutes), but the chat keeps a
// message on screen for hours, so by the time an attendant plays the audio,
// reopens the image or downloads the file the link has expired and the media
// shows as unavailable until the page is reloaded. The page now asks for a
// fresh link on demand instead.
func RefreshMessageMediaURL(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		conversationID := c.Params("id")
		messageID := c.Params("messageId")

		// Scoped by conversation and company: the access middleware already
		// vetted the conversation, and this ties the message to it so one
		// conversation's access can't be used to mint links for another's.
		var exists bool
		if err := svc.DB.QueryRow(`
			SELECT EXISTS (
				SELECT 1 FROM messages
				WHERE id = $1 AND conversation_id = $2 AND company_id = $3
				  AND media_url IS NOT NULL AND media_url <> ''
			)
		`, messageID, conversationID, companyID).Scan(&exists); err != nil {
			log.Printf("[CONVERSATIONS] failed to look up media for message %s: %v", messageID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Falha ao renovar o link da mídia"})
		}
		if !exists {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Mídia não encontrada"})
		}

		return c.JSON(fiber.Map{
			"media_url": signedMediaPath(messageID, companyID, svc.Config.JWTSecret, time.Now().Add(5*time.Minute)),
		})
	}
}

func SendTextMessage(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)
		conversationID := c.Params("id")

		var body struct {
			Content   string  `json:"content"`
			IsPrivate bool    `json:"is_private"`
			ReplyToID *string `json:"reply_to_id"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		if body.Content == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Content is required"})
		}
		if !body.IsPrivate {
			var blocked bool
			_ = svc.DB.QueryRow(`SELECT co.is_blocked FROM conversations c JOIN contacts co ON co.id = c.contact_id WHERE c.id = $1 AND c.company_id = $2`, conversationID, companyID).Scan(&blocked)
			if blocked {
				return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Este contato está bloqueado"})
			}
			if err := svc.Message.ReopenToReply(conversationID, companyID); err != nil {
				return reopenError(c, err)
			}
		}

		req := &services.SendTextMessageRequest{
			ConversationID: conversationID,
			Content:        body.Content,
			IsPrivate:      body.IsPrivate,
		}

		msg, err := svc.Message.SaveAndSendMessage(companyID, userID, req)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		if !body.IsPrivate {
			if err := svc.Message.AutoAssignIfUnassigned(conversationID, userID, companyID); err != nil {
				log.Printf("[CONVERSATIONS] failed to auto-assign conversation %s: %v", conversationID, err)
			}
		}
		// If not private, send through the conversation channel
		if !body.IsPrivate {
			var channelType string
			_ = svc.DB.QueryRow(`
				SELECT COALESCE(ch.type, '')
				FROM conversations c
				LEFT JOIN channels ch ON c.channel_id = ch.id
				WHERE c.id = $1 AND c.company_id = $2
			`, conversationID, companyID).Scan(&channelType)

			if channelType == "email" {
				externalID, err := svc.Email.SendReply(companyID, conversationID, body.Content)
				if err != nil {
					if _, dbErr := svc.DB.Exec("UPDATE messages SET status = 'failed' WHERE id = $1 AND company_id = $2", msg.ID, companyID); dbErr != nil {
						log.Printf("[CONVERSATIONS] failed to mark message %s as failed: %v", msg.ID, dbErr)
					}
					return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
				}
				if externalID != "" {
					if _, dbErr := svc.DB.Exec("UPDATE messages SET external_id = $1, status = 'sent' WHERE id = $2 AND company_id = $3", externalID, msg.ID, companyID); dbErr != nil {
						log.Printf("[CONVERSATIONS] failed to update message %s external_id: %v", msg.ID, dbErr)
					}
				}
			}

			// Get contact phone and instance
			var phone, instanceName string
			err := svc.DB.QueryRow(`
				SELECT co.phone, wi.instance_name
				FROM conversations c
				JOIN contacts co ON c.contact_id = co.id
				JOIN channels ch ON c.channel_id = ch.id
				JOIN whatsapp_instances wi ON wi.channel_id = ch.id
				WHERE c.id = $1 AND c.company_id = $2
			`, conversationID, companyID).Scan(&phone, &instanceName)

			// The widget has no phone or instance: the visitor gets the
			// message through the WebSocket broadcast and polling below.
			if channelType != "email" && channelType != "webchat" {
				// Without this the lookup failing just skipped the send: the
				// message stayed stored as 'sent', the WebSocket had already
				// announced it, and the handler returned success — so the
				// attendant believed the customer got a reply that was never
				// transmitted. Same failure the media path already guards.
				if err != nil || phone == "" || instanceName == "" {
					log.Printf("[CONVERSATIONS] cannot send message %s on conversation %s: channel lookup failed (err=%v phoneMissing=%t instanceMissing=%t)",
						msg.ID, conversationID, err, phone == "", instanceName == "")
					if _, dbErr := svc.DB.Exec("UPDATE messages SET status = 'failed' WHERE id = $1 AND company_id = $2", msg.ID, companyID); dbErr != nil {
						log.Printf("[CONVERSATIONS] failed to mark message %s as failed: %v", msg.ID, dbErr)
					}
					return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Canal de WhatsApp indisponível para esta conversa"})
				}

				// Get agent name to prefix message
				var agentName string
				svc.DB.QueryRow("SELECT name FROM users WHERE id = $1", userID).Scan(&agentName)

				// Build message with agent name prefix
				messageToSend := body.Content
				if agentName != "" {
					messageToSend = "*" + agentName + ":*\n" + body.Content
				}

				// Get quoted message external_id if replying
				var quotedExternalID string
				if body.ReplyToID != nil && *body.ReplyToID != "" {
					svc.DB.QueryRow("SELECT COALESCE(external_id, '') FROM messages WHERE id = $1 AND company_id = $2", *body.ReplyToID, companyID).Scan(&quotedExternalID)
				}

				externalID, err := svc.Evolution.SendTextMessageWithQuote(instanceName, phone, normalizeOutgoingWhatsAppLinks(messageToSend), quotedExternalID)
				if err != nil {
					if _, dbErr := svc.DB.Exec("UPDATE messages SET status = 'failed' WHERE id = $1 AND company_id = $2", msg.ID, companyID); dbErr != nil {
						log.Printf("[CONVERSATIONS] failed to mark message %s as failed: %v", msg.ID, dbErr)
					}
					return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
				}
				if externalID != "" {
					if _, dbErr := svc.DB.Exec("UPDATE messages SET external_id = $1 WHERE id = $2", externalID, msg.ID); dbErr != nil {
						log.Printf("[CONVERSATIONS] failed to update message %s external_id: %v", msg.ID, dbErr)
					}
				}
			}
		}

		// A note, or a message that could not be sent, is not an answer.
		if !body.IsPrivate {
			svc.Message.MarkFirstResponse(conversationID, companyID)
		}

		// Save reply-to info if replying
		if body.ReplyToID != nil && *body.ReplyToID != "" {
			var replyContent, replySender string
			svc.DB.QueryRow(`
				SELECT COALESCE(m.content, '📎 Mídia'),
					   CASE WHEN m.sender_type = 'user' THEN COALESCE(u.name, 'Atendente') ELSE COALESCE(c.name, 'Contato') END
				FROM messages m
				LEFT JOIN users u ON m.sender_type = 'user' AND m.sender_id = u.id
				LEFT JOIN contacts c ON m.sender_type = 'contact' AND m.sender_id = c.id
				WHERE m.id = $1 AND m.company_id = $2
			`, *body.ReplyToID, companyID).Scan(&replyContent, &replySender)

			if _, err := svc.DB.Exec("UPDATE messages SET reply_to_id = $1, reply_to_content = $2, reply_to_sender = $3 WHERE id = $4 AND company_id = $5",
				*body.ReplyToID, replyContent, replySender, msg.ID, companyID); err != nil {
				log.Printf("[CONVERSATIONS] failed to save reply-to info for message %s: %v", msg.ID, err)
			}
		}

		// Push agent message to the widget visitor in real-time (if this is not a private note)
		if !body.IsPrivate {
			var agentNameForWidget, agentAvatarForWidget string
			svc.DB.QueryRow("SELECT COALESCE(name, ''), COALESCE(avatar_url, '') FROM users WHERE id = $1", userID).Scan(&agentNameForWidget, &agentAvatarForWidget)
			svc.WSHub.BroadcastToRoom("widget:"+conversationID, "new_message", map[string]interface{}{
				"id": msg.ID, "conversation_id": conversationID,
				"sender_type": "user", "content": body.Content, "message_type": "text",
				"sender_name": agentNameForWidget, "sender_avatar": agentAvatarForWidget,
				"created_at": msg.CreatedAt,
			})
		}
		if !body.IsPrivate {
			var contactID string
			if err := svc.DB.QueryRow("SELECT contact_id FROM conversations WHERE id = $1 AND company_id = $2", conversationID, companyID).Scan(&contactID); err == nil {
				logAuditEvent(svc.DB, c, "message.send", "contact", contactID, fiber.Map{"conversation_id": conversationID, "message_id": msg.ID, "message_type": "text"})
			}
		}

		return c.Status(fiber.StatusCreated).JSON(msg)
	}
}

func isWebchatConversation(db *sql.DB, conversationID, companyID string) bool {
	return conversationChannelType(db, conversationID, companyID) == "webchat"
}

func conversationChannelType(db *sql.DB, conversationID, companyID string) string {
	var channelType string
	_ = db.QueryRow(`
		SELECT COALESCE(ch.type, '')
		FROM conversations c
		LEFT JOIN channels ch ON c.channel_id = ch.id
		WHERE c.id = $1 AND c.company_id = $2
	`, conversationID, companyID).Scan(&channelType)
	return channelType
}

// widgetMediaLinkTTL stays under the 10 minutes MediaProxy accepts.
const widgetMediaLinkTTL = 9 * time.Minute

// announceMedia shows an attendant's file on the screens of the team.
func announceMedia(svc *services.Container, conversationID, companyID, userID, msgID, content, preview, mediaType, fileName string) {
	var agentName string
	_ = svc.DB.QueryRow("SELECT COALESCE(name, '') FROM users WHERE id = $1", userID).Scan(&agentName)
	svc.WSHub.BroadcastToCompany(companyID, "new_message", map[string]interface{}{
		"id": msgID, "conversation_id": conversationID, "sender_type": "user", "sender_id": userID, "sender_name": agentName,
		"content": content, "preview": preview, "message_type": mediaType, "media_filename": fileName,
		"media_url": signedMediaPath(msgID, companyID, svc.Config.JWTSecret, time.Now().Add(widgetMediaLinkTTL)),
		"status":    "sent", "created_at": time.Now(),
	})
}

// pushMediaToWidget delivers an attendant's file to the website visitor.
func pushMediaToWidget(svc *services.Container, conversationID, companyID, userID, msgID, content, mediaType string) {
	var agentName, agentAvatar string
	_ = svc.DB.QueryRow("SELECT COALESCE(name, ''), COALESCE(avatar_url, '') FROM users WHERE id = $1", userID).Scan(&agentName, &agentAvatar)
	svc.WSHub.BroadcastToRoom("widget:"+conversationID, "new_message", map[string]interface{}{
		"id": msgID, "conversation_id": conversationID,
		"sender_type": "user", "content": content, "message_type": mediaType,
		"media_url":   signedMediaPath(msgID, companyID, svc.Config.JWTSecret, time.Now().Add(widgetMediaLinkTTL)),
		"sender_name": agentName, "sender_avatar": agentAvatar,
		"created_at": time.Now(),
	})
}

func SendMediaMessage(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)
		conversationID := c.Params("id")

		var body struct {
			MediaURL    string `json:"media_url"`
			MediaBase64 string `json:"media_base64"`
			MediaType   string `json:"media_type"`
			Caption     string `json:"caption"`
			FileName    string `json:"file_name"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		var blocked bool
		_ = svc.DB.QueryRow(`SELECT co.is_blocked FROM conversations c JOIN contacts co ON co.id = c.contact_id WHERE c.id = $1 AND c.company_id = $2`, conversationID, companyID).Scan(&blocked)
		if blocked {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Este contato está bloqueado"})
		}
		if conversationChannelType(svc.DB, conversationID, companyID) == "email" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Conversas de e-mail aceitam apenas texto, sem arquivos nem áudios"})
		}
		if err := svc.Message.ReopenToReply(conversationID, companyID); err != nil {
			return reopenError(c, err)
		}
		if err := svc.Message.PauseAutomationForConversation(conversationID); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		// Get contact phone and instance
		var phone, instanceName string
		svc.DB.QueryRow(`
			SELECT co.phone, wi.instance_name
			FROM conversations c
			JOIN contacts co ON c.contact_id = co.id
			JOIN channels ch ON c.channel_id = ch.id
			JOIN whatsapp_instances wi ON wi.channel_id = ch.id
			WHERE c.id = $1 AND c.company_id = $2
		`, conversationID, companyID).Scan(&phone, &instanceName)
		webchat := isWebchatConversation(svc.DB, conversationID, companyID)

		// Save file to disk and send via WhatsApp
		var savedFileName string
		var externalID string
		if body.MediaBase64 != "" {
			ext := services.GetExtensionFromBase64(body.MediaBase64)
			if ext == "" {
				ext = services.GetExtensionFromType(body.MediaType)
			}
			// Try to get extension from filename
			if body.FileName != "" {
				if dotIdx := strings.LastIndex(body.FileName, "."); dotIdx != -1 {
					ext = body.FileName[dotIdx:]
				}
			}
			var err error
			savedFileName, err = services.SaveBase64File(body.MediaBase64, ext)
			if err != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to save file"})
			}
			if err := scanSavedUpload(savedFileName, svc.Config.ClamAVAddr); err != nil {
				return c.Status(fiber.StatusUnprocessableEntity).JSON(fiber.Map{"error": "Arquivo bloqueado pela verificação de segurança"})
			}
		}

		// The actual WhatsApp send result was previously discarded here, so
		// the message always got stored (and shown to the attendant) as
		// "sent" even when it never reached the customer — e.g. the channel
		// wasn't connected, or Evolution API rejected the send.
		var sendErr error
		if webchat {
			if savedFileName == "" {
				sendErr = fmt.Errorf("nenhum arquivo enviado")
			}
		} else if phone == "" || instanceName == "" || savedFileName == "" {
			sendErr = fmt.Errorf("canal de WhatsApp não conectado para esta conversa")
		} else {
			baseURL := publicBaseURL(svc.Config.EvolutionWebhookURL)
			mediaPublicURL := signedUploadURL(baseURL, savedFileName, svc.Config.JWTSecret, time.Now().Add(10*time.Minute))
			externalID, sendErr = svc.Evolution.SendMediaMessage(instanceName, phone, body.MediaType, mediaPublicURL, body.Caption, body.FileName)
		}
		status := "sent"
		if sendErr != nil {
			status = "failed"
			log.Printf("[CONVERSATIONS] failed to send media message for conversation %s: %v", conversationID, sendErr)
		}

		// Save message to DB with local file URL
		msgID := uuid.New().String()
		content := body.Caption
		if content == "" {
			content = body.FileName
		}
		preview := "📎 " + content
		if strings.TrimSpace(content) == "" {
			preview = "📎 Arquivo"
		}
		mediaURL := "/uploads/" + savedFileName

		if _, err := svc.DB.Exec(`
			INSERT INTO messages (id, conversation_id, company_id, sender_type, sender_id, content, message_type, media_url, media_filename, external_id, status)
			VALUES ($1, $2, $3, 'user', $4, $5, $6, $7, $8, $9, $10)
		`, msgID, conversationID, companyID, userID, content, body.MediaType, mediaURL, body.FileName, externalID, status); err != nil {
			log.Printf("[CONVERSATIONS] failed to save media message for conversation %s: %v", conversationID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to save message"})
		}

		if _, err := svc.DB.Exec(`UPDATE conversations SET last_message_at = NOW(), last_message_preview = $1, updated_at = NOW() WHERE id = $2`,
			preview, conversationID); err != nil {
			log.Printf("[CONVERSATIONS] failed to update conversation %s preview: %v", conversationID, err)
		}
		if err := svc.Message.AutoAssignIfUnassigned(conversationID, userID, companyID); err != nil {
			log.Printf("[CONVERSATIONS] failed to auto-assign conversation %s: %v", conversationID, err)
		}

		if sendErr != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": sendErr.Error()})
		}
		svc.Message.MarkFirstResponse(conversationID, companyID)
		announceMedia(svc, conversationID, companyID, userID, msgID, content, preview, body.MediaType, body.FileName)
		if webchat {
			pushMediaToWidget(svc, conversationID, companyID, userID, msgID, content, body.MediaType)
		}

		return c.Status(fiber.StatusCreated).JSON(fiber.Map{
			"id":              msgID,
			"conversation_id": conversationID,
			"sender_type":     "user",
			"content":         content,
			"message_type":    body.MediaType,
			"media_filename":  body.FileName,
			"status":          status,
			"created_at":      time.Now(),
		})
	}
}

func SendAudioMessage(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)
		conversationID := c.Params("id")

		var body struct {
			AudioURL    string `json:"audio_url"`
			AudioBase64 string `json:"audio_base64"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		var blocked bool
		_ = svc.DB.QueryRow(`SELECT co.is_blocked FROM conversations c JOIN contacts co ON co.id = c.contact_id WHERE c.id = $1 AND c.company_id = $2`, conversationID, companyID).Scan(&blocked)
		if blocked {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Este contato está bloqueado"})
		}
		if conversationChannelType(svc.DB, conversationID, companyID) == "email" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Conversas de e-mail aceitam apenas texto, sem arquivos nem áudios"})
		}
		if err := svc.Message.ReopenToReply(conversationID, companyID); err != nil {
			return reopenError(c, err)
		}
		if err := svc.Message.PauseAutomationForConversation(conversationID); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		// Save audio file to disk
		var savedFileName string
		if body.AudioBase64 != "" {
			ext := services.GetExtensionFromBase64(body.AudioBase64)
			if ext == "" {
				ext = ".ogg"
			}
			var err error
			savedFileName, err = services.SaveBase64File(body.AudioBase64, ext)
			if err != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to save audio"})
			}
			if err := scanSavedUpload(savedFileName, svc.Config.ClamAVAddr); err != nil {
				return c.Status(fiber.StatusUnprocessableEntity).JSON(fiber.Map{"error": "Áudio bloqueado pela verificação de segurança"})
			}
		}

		// Get contact phone and instance
		var phone, instanceName string
		svc.DB.QueryRow(`
			SELECT co.phone, wi.instance_name
			FROM conversations c
			JOIN contacts co ON c.contact_id = co.id
			JOIN channels ch ON c.channel_id = ch.id
			JOIN whatsapp_instances wi ON wi.channel_id = ch.id
			WHERE c.id = $1 AND c.company_id = $2
		`, conversationID, companyID).Scan(&phone, &instanceName)

		// Send audio via Evolution API using the public URL of the saved file
		var externalID string
		webchat := false
		var sendErr error
		if isWebchatConversation(svc.DB, conversationID, companyID) {
			webchat = true
			if savedFileName == "" {
				sendErr = fmt.Errorf("nenhum áudio enviado")
			}
		} else if phone == "" || instanceName == "" || savedFileName == "" {
			sendErr = fmt.Errorf("canal de WhatsApp não conectado para esta conversa")
		} else {
			baseURL := publicBaseURL(svc.Config.EvolutionWebhookURL)
			audioPublicURL := signedUploadURL(baseURL, savedFileName, svc.Config.JWTSecret, time.Now().Add(10*time.Minute))
			externalID, sendErr = svc.Evolution.SendAudioMessage(instanceName, phone, audioPublicURL)
		}
		status := "sent"
		if sendErr != nil {
			status = "failed"
			log.Printf("[CONVERSATIONS] failed to send audio message for conversation %s: %v", conversationID, sendErr)
		}

		// Save message to DB with local file URL
		msgID := uuid.New().String()
		mediaURL := "/uploads/" + savedFileName
		if _, err := svc.DB.Exec(`
			INSERT INTO messages (id, conversation_id, company_id, sender_type, sender_id, content, message_type, media_url, external_id, status)
			VALUES ($1, $2, $3, 'user', $4, '🎵 Áudio', 'audio', $5, $6, $7)
		`, msgID, conversationID, companyID, userID, mediaURL, externalID, status); err != nil {
			log.Printf("[CONVERSATIONS] failed to save audio message for conversation %s: %v", conversationID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to save message"})
		}

		// Update conversation
		if _, err := svc.DB.Exec(`UPDATE conversations SET last_message_at = NOW(), last_message_preview = '🎵 Áudio', updated_at = NOW() WHERE id = $1`, conversationID); err != nil {
			log.Printf("[CONVERSATIONS] failed to update conversation %s preview: %v", conversationID, err)
		}
		if err := svc.Message.AutoAssignIfUnassigned(conversationID, userID, companyID); err != nil {
			log.Printf("[CONVERSATIONS] failed to auto-assign conversation %s: %v", conversationID, err)
		}

		if sendErr != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": sendErr.Error()})
		}
		svc.Message.MarkFirstResponse(conversationID, companyID)
		announceMedia(svc, conversationID, companyID, userID, msgID, "🎵 Áudio", "🎵 Áudio", "audio", "")
		if webchat {
			pushMediaToWidget(svc, conversationID, companyID, userID, msgID, "🎵 Áudio", "audio")
		}

		return c.Status(fiber.StatusCreated).JSON(fiber.Map{
			"id":              msgID,
			"conversation_id": conversationID,
			"sender_type":     "user",
			"content":         "🎵 Áudio",
			"message_type":    "audio",
			"status":          status,
			"created_at":      time.Now(),
		})
	}
}

func DeleteMessage(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)
		roleSlug, _ := c.Locals("role_slug").(string)
		conversationID := c.Params("id")
		msgID := c.Params("msgId")

		// The access check covered the conversation of the address, so the
		// message has to belong to it.
		var senderID sql.NullString
		if err := svc.DB.QueryRow("SELECT sender_id FROM messages WHERE id = $1 AND conversation_id = $2 AND company_id = $3", msgID, conversationID, companyID).Scan(&senderID); err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Mensagem não encontrada"})
		}
		// Only allow deleting own messages (unless admin/supervisor)
		if roleSlug != "admin" && roleSlug != "super-admin" && roleSlug != "supervisor" && senderID.String != userID {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Você só pode apagar suas próprias mensagens"})
		}

		// The customer's next message brings in what campaigns sent; without
		// its content there, this one does not come back.
		if _, err := svc.DB.Exec(`
			UPDATE campaign_contact_messages sent SET content = NULL, media_url = NULL, media_filename = NULL
			FROM messages m
			WHERE m.id = $1 AND m.company_id = $2 AND m.metadata ->> 'campaign_id' IS NOT NULL AND sent.external_id = m.external_id
		`, msgID, companyID); err != nil {
			log.Printf("[CONVERSATIONS] failed to forget campaign message %s: %v", msgID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível apagar a mensagem"})
		}
		if _, err := svc.DB.Exec("DELETE FROM messages WHERE id = $1 AND conversation_id = $2 AND company_id = $3", msgID, conversationID, companyID); err != nil {
			log.Printf("[CONVERSATIONS] failed to delete message %s: %v", msgID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível apagar a mensagem"})
		}
		svc.WSHub.BroadcastToCompany(companyID, "message_deleted", map[string]interface{}{"conversation_id": conversationID, "message_id": msgID})

		return c.JSON(fiber.Map{"message": "Message deleted"})
	}
}
