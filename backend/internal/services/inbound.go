package services

import (
	"fmt"
	"hash/fnv"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/evocrm/backend/internal/safe"
	"github.com/evocrm/backend/internal/websocket"
	"github.com/google/uuid"
)

// senderLocks makes the messages of one customer wait for each other. Each
// webhook runs on its own goroutine, and the first messages of a new customer
// used to open one conversation each.
type senderLocks [256]sync.Mutex

func (l *senderLocks) lock(companyID, phone string) func() {
	hash := fnv.New32a()
	hash.Write([]byte(companyID + "|" + NormalizeEvolutionPhone(phone)))
	mutex := &l[hash.Sum32()%uint32(len(l))]
	mutex.Lock()
	return mutex.Unlock
}

// defaultPhoneReplyDelay is how long to wait before treating a message from
// our own number as typed on the phone. WhatsApp also echoes what the CRM
// sends, sometimes before the CRM has stored it.
const defaultPhoneReplyDelay = 10 * time.Second

// handlePhoneReply records an answer typed on the phone or on WhatsApp Web, so
// the team sees it and the bot steps aside. Only open conversations get it:
// the rest of what that phone sends may be private.
func (s *EvolutionService) handlePhoneReply(companyID string, channelID *string, instanceName, phone, messageID string, message map[string]interface{}) {
	if channelID == nil || phone == "" || messageID == "" {
		return
	}
	msgType, content, mediaURL := extractMessageContent(message)
	if content == "" && mediaURL == "" {
		return
	}
	safe.Go("phone-reply", func() {
		time.Sleep(s.phoneReplyDelay)
		defer s.senders.lock(companyID, phone)()
		if s.isMessageAlreadyStored(companyID, messageID) || s.isCampaignMessage(messageID) {
			return
		}
		contactID, found := FindContactIDByPhone(s.db, companyID, phone)
		if !found {
			return
		}
		var conversationID string
		if err := s.db.QueryRow(`
			SELECT id FROM conversations
			WHERE company_id = $1 AND contact_id = $2 AND channel_id = $3 AND status IN ('open', 'pending', 'in_progress')
			ORDER BY last_message_at DESC NULLS LAST, created_at DESC LIMIT 1
		`, companyID, contactID, *channelID).Scan(&conversationID); err != nil {
			return
		}
		if err := pauseConversationAutomationState(s.db, conversationID); err != nil {
			log.Printf("[WEBHOOK] failed to pause automation of %s after a reply by phone: %v", conversationID, err)
		}

		msgID := uuid.New().String()
		filename := extractMessageFilename(message, msgType)
		if _, err := s.db.Exec(`
			INSERT INTO messages (id, conversation_id, company_id, sender_type, content, message_type, media_url, media_filename, external_id, status, metadata)
			VALUES ($1, $2, $3, 'user', $4, $5, NULLIF($6, ''), NULLIF($7, ''), $8, 'sent',
			        jsonb_build_object('sender_name', $9::text, 'from_phone', true))
		`, msgID, conversationID, companyID, content, msgType, mediaURL, filename, messageID, phoneReplySender); err != nil {
			log.Printf("[WEBHOOK] failed to save reply typed on the phone: %v", err)
			return
		}
		broadcastMediaURL := ""
		if mediaURL != "" {
			safe.Go("media-download", func() { s.downloadAndSaveIncomingMedia(msgID, instanceName, msgType) })
			broadcastMediaURL = SignedMediaPath(msgID, companyID, s.cfg.JWTSecret, time.Now().Add(5*time.Minute))
		}
		preview := messagePreview(content, msgType)
		if _, err := s.db.Exec(`
			UPDATE conversations SET last_message_at = NOW(), last_message_preview = $1, unread_count = 0,
				first_response_at = COALESCE(first_response_at, NOW()), updated_at = NOW()
			WHERE id = $2
		`, preview, conversationID); err != nil {
			log.Printf("[WEBHOOK] failed to update conversation %s after a reply by phone: %v", conversationID, err)
		}
		s.wsHub.BroadcastToCompany(companyID, websocket.EventNewMessage, map[string]interface{}{
			"id": msgID, "conversation_id": conversationID, "sender_type": "user", "sender_name": phoneReplySender,
			"content": content, "preview": preview, "message_type": msgType, "media_url": broadcastMediaURL,
			"media_filename": filename, "external_id": messageID, "status": "sent", "created_at": time.Now(),
		})
	})
}

const phoneReplySender = "Pelo celular"

func (s *EvolutionService) isCampaignMessage(messageID string) bool {
	var exists bool
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM campaign_contact_messages WHERE external_id = $1)`, messageID).Scan(&exists)
	return err == nil && exists
}

// MessagePreview is the short text the conversation list shows.
func MessagePreview(content, msgType string) string { return messagePreview(content, msgType) }

func messagePreview(content, msgType string) string {
	if preview := truncatePreview(content, 100); preview != "" {
		return preview
	}
	return mediaPreviewLabel(msgType)
}

var vcardPhonePattern = regexp.MustCompile(`(?im)^[^\r\n:]*TEL[^\r\n:]*:([^\r\n]+)`)

func contactCardText(card map[string]interface{}) string {
	name, _ := card["displayName"].(string)
	vcard, _ := card["vcard"].(string)
	lines := []string{"👤 Contato: " + strings.TrimSpace(name)}
	for _, match := range vcardPhonePattern.FindAllStringSubmatch(vcard, -1) {
		lines = append(lines, strings.TrimSpace(match[1]))
	}
	return strings.Join(lines, "\n")
}

func messageObject(parent map[string]interface{}, key string) map[string]interface{} {
	value, _ := parent[key].(map[string]interface{})
	return value
}

// describeSpecialMessage turns the kinds WhatsApp shows as cards into text.
// They used to be dropped and nobody knew the customer had sent anything.
func describeSpecialMessage(message map[string]interface{}) string {
	for _, key := range []string{"locationMessage", "liveLocationMessage"} {
		location := messageObject(message, key)
		if location == nil {
			continue
		}
		latitude, okLat := location["degreesLatitude"].(float64)
		longitude, okLng := location["degreesLongitude"].(float64)
		text := strings.TrimSpace("📍 Localização " + strings.Join(strings.Fields(firstNonEmptyString(location, "name")+" "+firstNonEmptyString(location, "address", "caption")), " "))
		if okLat && okLng {
			text += fmt.Sprintf("\nhttps://www.google.com/maps?q=%.6f,%.6f", latitude, longitude)
		}
		return text
	}
	if card := messageObject(message, "contactMessage"); card != nil {
		return contactCardText(card)
	}
	if list := messageObject(message, "contactsArrayMessage"); list != nil {
		cards, _ := list["contacts"].([]interface{})
		texts := []string{}
		for _, item := range cards {
			if card, ok := item.(map[string]interface{}); ok {
				texts = append(texts, contactCardText(card))
			}
		}
		if len(texts) == 0 {
			return contactCardText(list)
		}
		return strings.Join(texts, "\n\n")
	}
	for _, key := range []string{"pollCreationMessage", "pollCreationMessageV2", "pollCreationMessageV3"} {
		poll := messageObject(message, key)
		if poll == nil {
			continue
		}
		text := "📊 Enquete: " + firstNonEmptyString(poll, "name")
		options, _ := poll["options"].([]interface{})
		for _, item := range options {
			if option, ok := item.(map[string]interface{}); ok {
				text += "\n• " + firstNonEmptyString(option, "optionName")
			}
		}
		return text
	}

	// Menus and buttons sent by a customer who also uses a bot or a CRM.
	if text := firstNonEmptyString(messageObject(message, "buttonsMessage"), "contentText"); text != "" {
		return text
	}
	if text := firstNonEmptyString(messageObject(message, "listMessage"), "description", "title"); text != "" {
		return text
	}
	if text := firstNonEmptyString(messageObject(messageObject(message, "templateMessage"), "hydratedTemplate"), "hydratedContentText"); text != "" {
		return text
	}
	return firstNonEmptyString(messageObject(messageObject(message, "interactiveMessage"), "body"), "text")
}

// ShowCampaignMessages records what a campaign sent in the recipient's open
// conversation. Without one nothing is opened, or each campaign would fill the
// queue; the messages come in when the customer answers.
func (s *EvolutionService) ShowCampaignMessages(campaignContactID string) {
	var companyID, contactID, conversationID string
	if err := s.db.QueryRow(`
		SELECT conv.company_id, conv.contact_id, conv.id
		FROM campaign_contacts recipient
		JOIN campaigns c ON c.id = recipient.campaign_id
		JOIN conversations conv ON conv.contact_id = recipient.contact_id AND conv.company_id = c.company_id AND conv.channel_id = c.channel_id
		WHERE recipient.id = $1 AND conv.status IN ('open', 'pending', 'in_progress')
		ORDER BY conv.last_message_at DESC NULLS LAST LIMIT 1
	`, campaignContactID).Scan(&companyID, &contactID, &conversationID); err != nil {
		return
	}
	s.importCampaignMessages(companyID, contactID, conversationID)
}

func (s *EvolutionService) importCampaignMessages(companyID, contactID, conversationID string) {
	tx, err := s.db.Begin()
	if err != nil {
		log.Printf("[CAMPAIGN] failed to show campaign messages in conversation %s: %v", conversationID, err)
		return
	}
	defer tx.Rollback()
	// The campaign and the customer's answer can get here at the same time.
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext('campaign-messages:' || $1))`, conversationID); err != nil {
		return
	}
	rows, err := tx.Query(`
		INSERT INTO messages (id, conversation_id, company_id, sender_type, content, message_type, media_url, media_filename, external_id, status, metadata, created_at)
		SELECT uuid_generate_v4(), conv.id, conv.company_id, 'bot', sent.content, sent.message_type, sent.media_url, LEFT(sent.media_filename, 255),
		       sent.external_id, sent.status, jsonb_build_object('bot_name', 'Campanha', 'campaign_id', c.id::text), sent.created_at
		FROM conversations conv
		JOIN campaigns c ON c.company_id = conv.company_id AND c.channel_id = conv.channel_id
		JOIN campaign_contacts recipient ON recipient.campaign_id = c.id AND recipient.contact_id = conv.contact_id
		JOIN campaign_contact_messages sent ON sent.campaign_contact_id = recipient.id
		WHERE conv.id = $1 AND conv.company_id = $2 AND conv.contact_id = $3
		  AND sent.content IS NOT NULL AND sent.created_at > NOW() - INTERVAL '7 days'
		  AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.company_id = conv.company_id AND m.external_id = sent.external_id)
		RETURNING id, COALESCE(content, ''), message_type, COALESCE(media_url, ''), COALESCE(media_filename, ''), status, created_at
	`, conversationID, companyID, contactID)
	if err != nil {
		log.Printf("[CAMPAIGN] failed to show campaign messages in conversation %s: %v", conversationID, err)
		return
	}
	defer rows.Close()
	shown := []map[string]interface{}{}
	for rows.Next() {
		var id, content, msgType, mediaURL, filename, status string
		var createdAt time.Time
		if rows.Scan(&id, &content, &msgType, &mediaURL, &filename, &status, &createdAt) != nil {
			continue
		}
		if mediaURL != "" {
			mediaURL = SignedMediaPath(id, companyID, s.cfg.JWTSecret, time.Now().Add(5*time.Minute))
		}
		shown = append(shown, map[string]interface{}{
			"id": id, "conversation_id": conversationID, "sender_type": "bot", "sender_name": "Campanha",
			"content": content, "preview": messagePreview(content, msgType), "message_type": msgType,
			"media_url": mediaURL, "media_filename": filename, "status": status, "created_at": createdAt,
		})
	}
	rows.Close()
	if err := tx.Commit(); err != nil {
		log.Printf("[CAMPAIGN] failed to show campaign messages in conversation %s: %v", conversationID, err)
		return
	}
	for _, message := range shown {
		s.wsHub.BroadcastToCompany(companyID, websocket.EventNewMessage, message)
	}
}
