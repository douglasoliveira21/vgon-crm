package services

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/evocrm/backend/internal/config"
	"github.com/evocrm/backend/internal/models"
	"github.com/evocrm/backend/internal/safe"
	"github.com/evocrm/backend/internal/websocket"
	"github.com/google/uuid"
)

type EvolutionService struct {
	cfg       *config.Config
	db        *sql.DB
	wsHub     *websocket.Hub
	client    *http.Client
	botEngine *BotEngine
	glpiFlow  *GLPIFlowEngine

	senders         senderLocks
	phoneReplyDelay time.Duration
	photoSyncPause  time.Duration
}

var nonDigitPhoneChars = regexp.MustCompile(`\D+`)

// NormalizeEvolutionPhone reduces a phone number (raw input, a WhatsApp JID,
// or anything in between) to a canonical digit string. Contacts are matched
// and created by comparing this exact string, so every code path that turns
// a phone number into a `contacts.phone` value — starting a conversation
// manually, or resolving one from an incoming WhatsApp webhook — MUST go
// through this same function, or two representations of the same real
// number (e.g. with/without the "55" country code) silently become two
// different contacts with two separate, split conversations.
func NormalizeEvolutionPhone(phone string) string {
	phone = strings.TrimSpace(phone)
	if phone == "" || strings.Contains(phone, "@g.us") {
		return phone
	}
	if at := strings.Index(phone, "@"); at >= 0 {
		phone = phone[:at]
	}
	digits := nonDigitPhoneChars.ReplaceAllString(phone, "")
	if len(digits) == 10 || len(digits) == 11 {
		return "55" + digits
	}
	return digits
}

// BrazilianPhoneNinthDigitVariant returns the alternate form of a normalized
// Brazilian mobile number with the "nono dígito" toggled — added if missing,
// removed if present. WhatsApp's own JID for an account doesn't always agree
// with however a number was typed/imported elsewhere on whether that extra
// digit is included, so without checking both forms, the exact-match lookup
// in NormalizeEvolutionPhone's callers can fail to find an existing contact
// and create a duplicate. Returns "" when the input isn't a normalizable
// 12/13-digit "55"-prefixed number.
func BrazilianPhoneNinthDigitVariant(phone string) string {
	if !strings.HasPrefix(phone, "55") {
		return ""
	}
	rest := phone[2:]
	switch len(rest) {
	case 11: // area code (2) + 9-digit mobile number, e.g. 31 9 87654321
		if rest[2] == '9' {
			return "55" + rest[:2] + rest[3:]
		}
	case 10: // area code (2) + 8-digit legacy number, e.g. 31 87654321
		return "55" + rest[:2] + "9" + rest[2:]
	}
	return ""
}

// FindContactIDByPhone resolves a phone number to an existing contact,
// considering both Brazilian "nono dígito" forms in a single lookup and always
// preferring the oldest matching row.
//
// Checking the exact form first and only falling back to the variant when that
// misses is not enough. Once both forms exist as separate contact rows — the
// WhatsApp contact sync stores whatever form the JID uses, while an agent may
// type the other one — each caller exact-matches whichever row its own format
// points at and never reaches the fallback. The agent's outgoing conversation
// then attaches to one contact and the contact's incoming replies to the
// other, splitting into two chats that stay split forever. Considering both
// forms with a stable winner makes every caller agree on one contact.
func FindContactIDByPhone(db *sql.DB, companyID, phone string) (string, bool) {
	phone = NormalizeEvolutionPhone(phone)
	if phone == "" {
		return "", false
	}
	variant := BrazilianPhoneNinthDigitVariant(phone)
	if variant == "" {
		variant = phone
	}
	var contactID string
	if err := db.QueryRow(`
		SELECT id FROM contacts
		WHERE company_id = $1 AND phone IN ($2, $3)
		ORDER BY created_at ASC NULLS LAST
		LIMIT 1
	`, companyID, phone, variant).Scan(&contactID); err != nil {
		return "", false
	}
	return contactID, true
}

func evolutionSendError(kind string, statusCode int, body []byte) error {
	var parsed struct {
		Response struct {
			Message []struct {
				Number string `json:"number"`
				Exists *bool  `json:"exists"`
			} `json:"message"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil {
		for _, msg := range parsed.Response.Message {
			if msg.Exists != nil && !*msg.Exists {
				return fmt.Errorf("número não encontrado no WhatsApp: %s", msg.Number)
			}
		}
	}
	return fmt.Errorf("evolution send %s returned %d: %s", kind, statusCode, string(body))
}

func NewEvolutionService(cfg *config.Config, db *sql.DB, wsHub *websocket.Hub) *EvolutionService {
	return &EvolutionService{
		cfg:   cfg,
		db:    db,
		wsHub: wsHub,
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
		phoneReplyDelay: defaultPhoneReplyDelay,
		photoSyncPause:  500 * time.Millisecond,
	}
}

// CreateInstanceRequest represents the request to create a WhatsApp instance
type CreateInstanceRequest struct {
	InstanceName string `json:"instance_name"`
	CompanyID    string `json:"company_id"`
	ChannelName  string `json:"channel_name"`
}

// EvolutionCreateResponse represents the Evolution API response
type EvolutionCreateResponse struct {
	Instance struct {
		InstanceName string `json:"instanceName"`
		InstanceID   string `json:"instanceId"`
		Status       string `json:"status"`
	} `json:"instance"`
	Hash   map[string]string `json:"hash"`
	QRCode struct {
		Code   string `json:"code"`
		Base64 string `json:"base64"`
	} `json:"qrcode"`
	Settings map[string]interface{} `json:"settings"`
}

// evolutionWebhookEvents is the single source of truth for the event
// subscription. It used to be spelled out at each call site, which is how an
// instance could end up silently never receiving a newly added event type.
var evolutionWebhookEvents = []string{
	"MESSAGES_UPSERT",
	"MESSAGES_UPDATE",
	"MESSAGES_DELETE",
	"SEND_MESSAGE",
	"CONNECTION_UPDATE",
	"CONTACTS_UPSERT",
	"QRCODE_UPDATED",
	"PRESENCE_UPDATE",
}

// InstanceWebhookURL builds the callback URL Evolution posts events to,
// carrying the shared secret. The endpoint is otherwise open to anyone who
// guesses an instance name, who could then forge inbound customer messages —
// which drives the bot into sending real WhatsApp messages from the tenant's
// own number — or forge connection events that take channels offline.
func (s *EvolutionService) InstanceWebhookURL(instanceName string) string {
	base := fmt.Sprintf("%s/%s", s.cfg.EvolutionWebhookURL, instanceName)
	if s.cfg.EvolutionWebhookToken == "" {
		return base
	}
	return base + "?token=" + url.QueryEscape(s.cfg.EvolutionWebhookToken)
}

func (s *EvolutionService) webhookConfig(instanceName string) map[string]interface{} {
	config := map[string]interface{}{
		"url":     s.InstanceWebhookURL(instanceName),
		"enabled": true,
		"events":  evolutionWebhookEvents,
	}
	if s.cfg.EvolutionWebhookToken != "" {
		// Only newer Evolution versions forward custom headers; the token is
		// in the URL too, so authentication still works without them.
		config["headers"] = map[string]string{
			"authorization": "Bearer " + s.cfg.EvolutionWebhookToken,
		}
	}
	return config
}

// CreateInstance creates a new WhatsApp instance via Evolution API
func (s *EvolutionService) CreateInstance(req *CreateInstanceRequest) (*models.WhatsAppInstance, error) {
	if err := CheckChannelLimit(s.db, req.CompanyID); err != nil {
		return nil, err
	}
	payload := map[string]interface{}{
		"instanceName": req.InstanceName,
		"qrcode":       true,
		"integration":  "WHATSAPP-BAILEYS",
		"webhook":      s.webhookConfig(req.InstanceName),
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequest("POST", fmt.Sprintf("%s/instance/create", s.cfg.EvolutionAPIURL), bytes.NewBuffer(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("apikey", s.cfg.EvolutionAPIKey)

	resp, err := s.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to call Evolution API: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Evolution API error (status %d): %s", resp.StatusCode, string(respBody))
	}

	// Parse response flexibly (Evolution API v2.x format varies)
	var rawResp map[string]interface{}
	if err := json.Unmarshal(respBody, &rawResp); err != nil {
		return nil, fmt.Errorf("failed to parse Evolution API response: %w", err)
	}

	// Extract instance info
	var instanceIDValue string
	var qrcodeBase64 string
	var token string

	if inst, ok := rawResp["instance"].(map[string]interface{}); ok {
		if id, ok := inst["instanceId"].(string); ok {
			instanceIDValue = id
		}
	}

	if qr, ok := rawResp["qrcode"].(map[string]interface{}); ok {
		if b64, ok := qr["base64"].(string); ok {
			qrcodeBase64 = b64
		}
	}

	if hash, ok := rawResp["hash"].(map[string]interface{}); ok {
		if apiKey, ok := hash["apikey"].(string); ok {
			token = apiKey
		}
	}

	// Also check top-level fields (v2.4.0 format)
	if qrcodeBase64 == "" {
		if b64, ok := rawResp["base64"].(string); ok {
			qrcodeBase64 = b64
		}
	}
	if token == "" {
		if t, ok := rawResp["token"].(string); ok {
			token = t
		}
	}

	// Create channel
	channelID := uuid.New().String()
	_, err = s.db.Exec(`
		INSERT INTO channels (id, company_id, name, type, status)
		VALUES ($1, $2, $3, 'whatsapp', 'connecting')
	`, channelID, req.CompanyID, req.ChannelName)
	if err != nil {
		return nil, fmt.Errorf("failed to create channel: %w", err)
	}

	// Save instance to database
	instanceID := uuid.New().String()
	webhookURL := s.InstanceWebhookURL(req.InstanceName)

	_, err = s.db.Exec(`
		INSERT INTO whatsapp_instances (id, company_id, channel_id, instance_name, instance_id, token, status, qrcode, webhook_url)
		VALUES ($1, $2, $3, $4, $5, $6, 'qr_code', $7, $8)
	`, instanceID, req.CompanyID, channelID, req.InstanceName, instanceIDValue, token, qrcodeBase64, webhookURL)
	if err != nil {
		return nil, fmt.Errorf("failed to save instance: %w", err)
	}

	instance := &models.WhatsAppInstance{
		ID:           instanceID,
		CompanyID:    req.CompanyID,
		ChannelID:    &channelID,
		InstanceName: req.InstanceName,
		InstanceID:   &instanceIDValue,
		Token:        &token,
		Status:       "qr_code",
		QRCode:       &qrcodeBase64,
		WebhookURL:   &webhookURL,
	}

	return instance, nil
}

// GetQRCode fetches the current QR code for an instance
func (s *EvolutionService) GetQRCode(instanceName string) (string, error) {
	httpReq, err := http.NewRequest("GET", fmt.Sprintf("%s/instance/connect/%s", s.cfg.EvolutionAPIURL, instanceName), nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("apikey", s.cfg.EvolutionAPIKey)

	resp, err := s.client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("failed to call Evolution API: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("Evolution API error (status %d): %s", resp.StatusCode, string(respBody))
	}

	var result map[string]interface{}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}

	base64 := extractEvolutionQRCode(result)
	if base64 != "" {
		if _, err := s.db.Exec("UPDATE whatsapp_instances SET qrcode = $1, status = 'qr_code', updated_at = NOW() WHERE instance_name = $2", base64, instanceName); err != nil {
			log.Printf("[EVOLUTION] failed to save QR code for instance %s: %v", instanceName, err)
		}
		if _, err := s.db.Exec("UPDATE channels SET status = 'connecting', updated_at = NOW() WHERE id = (SELECT channel_id FROM whatsapp_instances WHERE instance_name = $1)", instanceName); err != nil {
			log.Printf("[EVOLUTION] failed to update channel status for instance %s: %v", instanceName, err)
		}
		return base64, nil
	}

	return "", fmt.Errorf("no QR code available")
}

// GetConnectionStatus checks the connection status of an instance
func (s *EvolutionService) GetConnectionStatus(instanceName string) (string, error) {
	httpReq, err := http.NewRequest("GET", fmt.Sprintf("%s/instance/connectionState/%s", s.cfg.EvolutionAPIURL, instanceName), nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("apikey", s.cfg.EvolutionAPIKey)

	resp, err := s.client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("failed to call Evolution API: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("evolution connection state returned %d: %s", resp.StatusCode, string(respBody))
	}

	var result map[string]interface{}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}

	if instance, ok := result["instance"].(map[string]interface{}); ok {
		if state, ok := instance["state"].(string); ok {
			// Update status in database
			status := mapEvolutionStatus(state, instance)
			if status == "" {
				return s.getStoredInstanceStatus(instanceName), nil
			}
			if _, err := s.db.Exec("UPDATE whatsapp_instances SET status = $1, updated_at = NOW() WHERE instance_name = $2", status, instanceName); err != nil {
				log.Printf("[EVOLUTION] failed to update instance %s status: %v", instanceName, err)
			}
			if _, err := s.db.Exec("UPDATE channels SET status = $1, updated_at = NOW() WHERE id = (SELECT channel_id FROM whatsapp_instances WHERE instance_name = $2)", status, instanceName); err != nil {
				log.Printf("[EVOLUTION] failed to update channel status for instance %s: %v", instanceName, err)
			}
			return status, nil
		}
	}

	return s.getStoredInstanceStatus(instanceName), nil
}

// GetMediaBase64 fetches media content as base64 from Evolution API
func (s *EvolutionService) GetMediaBase64(instanceName, messageID string) (string, string, error) {
	// Get the external message ID and contact phone from our database
	var externalID string
	var contactPhone string
	var fromMe bool
	err := s.db.QueryRow(`
		SELECT m.external_id, co.phone, m.sender_type <> 'contact'
		FROM messages m
		JOIN conversations c ON m.conversation_id = c.id
		JOIN contacts co ON c.contact_id = co.id
		WHERE m.id = $1
	`, messageID).Scan(&externalID, &contactPhone, &fromMe)
	if err != nil || externalID == "" {
		return "", "", fmt.Errorf("external message ID not found")
	}

	// Build remoteJid from phone
	remoteJid := contactPhone + "@s.whatsapp.net"

	payload := map[string]interface{}{
		"message": map[string]interface{}{
			"key": map[string]interface{}{
				"id":        externalID,
				"remoteJid": remoteJid,
				"fromMe":    fromMe,
			},
		},
		"convertToMp4": false,
	}

	body, _ := json.Marshal(payload)

	httpReq, err := http.NewRequest("POST", fmt.Sprintf("%s/chat/getBase64FromMediaMessage/%s", s.cfg.EvolutionAPIURL, instanceName), bytes.NewBuffer(body))
	if err != nil {
		return "", "", fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("apikey", s.cfg.EvolutionAPIKey)

	resp, err := s.client.Do(httpReq)
	if err != nil {
		return "", "", fmt.Errorf("failed to call Evolution API: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		log.Printf("[MEDIA] Evolution API returned %d: %s", resp.StatusCode, string(respBody))
		return "", "", fmt.Errorf("Evolution API error (status %d)", resp.StatusCode)
	}

	var result map[string]interface{}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", "", fmt.Errorf("failed to parse response: %w", err)
	}

	base64Data, _ := result["base64"].(string)
	mimeType, _ := result["mimetype"].(string)

	// Also try "mediaUrl" field (some versions return direct URL)
	if base64Data == "" {
		if mediaURL, ok := result["mediaUrl"].(string); ok && mediaURL != "" {
			return "", "", fmt.Errorf("got mediaUrl instead of base64, fallback needed")
		}
		return "", "", fmt.Errorf("no base64 data in response")
	}

	// Remove data URI prefix if present
	if len(base64Data) > 100 && base64Data[:5] == "data:" {
		// Format: data:audio/ogg;base64,XXXX
		parts := splitOnce(base64Data, ",")
		if len(parts) == 2 {
			base64Data = parts[1]
		}
	}

	return base64Data, mimeType, nil
}

// downloadAndSaveIncomingMedia fetches a just-received contact message's
// media via Evolution API (which decrypts it) and saves it to local disk,
// updating the message's media_url to point at the saved file. Best-effort:
// on any failure the message keeps its original WhatsApp CDN URL, so the
// on-demand fetch in the media proxy handler still gets a chance to work —
// this only removes the time-sensitivity of that fallback for the common
// case of a message downloaded shortly after arriving.
func (s *EvolutionService) downloadAndSaveIncomingMedia(msgID, instanceName, msgType string) {
	base64Data, mimeType, err := s.GetMediaBase64(instanceName, msgID)
	if err != nil {
		log.Printf("[MEDIA] failed to eagerly download incoming media for message %s: %v", msgID, err)
		return
	}

	ext := MimeToExtension(mimeType)
	if ext == ".bin" {
		ext = GetExtensionFromType(msgType)
	}
	fileName, err := SaveBase64File(base64Data, ext)
	if err != nil {
		log.Printf("[MEDIA] failed to save eagerly downloaded media for message %s: %v", msgID, err)
		return
	}

	if _, err := s.db.Exec("UPDATE messages SET media_url = $1 WHERE id = $2", "/uploads/"+fileName, msgID); err != nil {
		log.Printf("[MEDIA] failed to update media_url for message %s: %v", msgID, err)
	}
}

// DisconnectInstance disconnects a WhatsApp instance
func (s *EvolutionService) DisconnectInstance(instanceName string) (err error) {
	// Whoever asked for it needs no "WhatsApp is down" alert.
	s.db.Exec("UPDATE whatsapp_instances SET disconnected_alerted_at = NOW() WHERE instance_name = $1", instanceName)
	defer func() {
		if err != nil {
			s.db.Exec("UPDATE whatsapp_instances SET disconnected_alerted_at = NULL WHERE instance_name = $1", instanceName)
		}
	}()
	httpReq, err := http.NewRequest("DELETE", fmt.Sprintf("%s/instance/logout/%s", s.cfg.EvolutionAPIURL, instanceName), nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("apikey", s.cfg.EvolutionAPIKey)

	resp, err := s.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("failed to call Evolution API: %w", err)
	}
	defer resp.Body.Close()
	if err := evolutionRemovalError("desconectar", resp); err != nil {
		return err
	}

	if _, err := s.db.Exec("UPDATE whatsapp_instances SET status = 'disconnected', qrcode = NULL, updated_at = NOW() WHERE instance_name = $1", instanceName); err != nil {
		log.Printf("[EVOLUTION] failed to mark instance %s disconnected: %v", instanceName, err)
	}
	if _, err := s.db.Exec("UPDATE channels SET status = 'disconnected', updated_at = NOW() WHERE id = (SELECT channel_id FROM whatsapp_instances WHERE instance_name = $1)", instanceName); err != nil {
		log.Printf("[EVOLUTION] failed to mark channel disconnected for instance %s: %v", instanceName, err)
	}

	return nil
}

// DisconnectCompany takes the company's numbers off the Evolution server,
// before its rows are erased: afterwards nobody would know their names.
func (s *EvolutionService) DisconnectCompany(companyID string) error {
	rows, err := s.db.Query("SELECT instance_name FROM whatsapp_instances WHERE company_id = $1 AND COALESCE(instance_name, '') <> ''", companyID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range names {
		if err := s.deleteRemoteInstance(name); err != nil {
			return err
		}
	}
	return nil
}

// DeleteInstance removes a WhatsApp instance
func (s *EvolutionService) DeleteInstance(instanceName string) error {
	if err := s.deleteRemoteInstance(instanceName); err != nil {
		return err
	}

	// The channel row stays because conversations point at it, but it must not
	// look connected (or count against the plan) without an instance.
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`
		UPDATE channels SET status = 'disconnected', is_active = false, updated_at = NOW()
		WHERE id = (SELECT channel_id FROM whatsapp_instances WHERE instance_name = $1)
	`, instanceName); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM whatsapp_instances WHERE instance_name = $1", instanceName); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *EvolutionService) deleteRemoteInstance(instanceName string) error {
	httpReq, err := http.NewRequest("DELETE", fmt.Sprintf("%s/instance/delete/%s", s.cfg.EvolutionAPIURL, instanceName), nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("apikey", s.cfg.EvolutionAPIKey)

	resp, err := s.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("failed to call Evolution API: %w", err)
	}
	defer resp.Body.Close()

	return evolutionRemovalError("remover", resp)
}

// evolutionRemovalError accepts the answers that mean the instance is already
// gone or logged out; anything else left WhatsApp connected.
func evolutionRemovalError(action string, resp *http.Response) error {
	if resp.StatusCode < 300 || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if strings.Contains(strings.ToLower(string(body)), "not connected") {
		return nil
	}
	return fmt.Errorf("o servidor do WhatsApp recusou %s (código %d): %s", action, resp.StatusCode, string(body))
}

// CheckChannelLimit enforces the plan's max_channels. The website chat channel
// is created by the widget itself and is not counted.
func CheckChannelLimit(db *sql.DB, companyID string) error {
	var used, limit int
	if err := db.QueryRow(`
		SELECT (SELECT COUNT(*) FROM channels
		        WHERE company_id = $1 AND type IN ('whatsapp', 'email') AND COALESCE(is_active, true)),
		       COALESCE((SELECT max_channels FROM companies WHERE id = $1), 0)
	`, companyID).Scan(&used, &limit); err != nil {
		return fmt.Errorf("falha ao verificar o limite de canais: %w", err)
	}
	if limit > 0 && used >= limit {
		return fmt.Errorf("Limite de canais atingido (%d/%d). Aumente o plano.", used, limit)
	}
	return nil
}

// SendTextMessage sends a text message via WhatsApp
func (s *EvolutionService) SendTextMessage(instanceName, phone, text string) (string, error) {
	return s.SendTextMessageWithQuote(instanceName, phone, text, "")
}

// SendTextMessageWithQuote sends a text message with optional quoted message
func (s *EvolutionService) SendTextMessageWithQuote(instanceName, phone, text, quotedMsgID string) (string, error) {
	phone = NormalizeEvolutionPhone(phone)
	payload := map[string]interface{}{
		"number":      phone,
		"text":        text,
		"linkPreview": false,
	}

	if quotedMsgID != "" {
		payload["quoted"] = map[string]interface{}{
			"key": map[string]interface{}{
				"id": quotedMsgID,
			},
		}
	}

	body, _ := json.Marshal(payload)

	httpReq, err := http.NewRequest("POST", fmt.Sprintf("%s/message/sendText/%s", s.cfg.EvolutionAPIURL, instanceName), bytes.NewBuffer(body))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("apikey", s.cfg.EvolutionAPIKey)

	resp, err := s.client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("failed to send message: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", evolutionSendError("text", resp.StatusCode, respBody)
	}

	var result map[string]interface{}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}

	if key, ok := result["key"].(map[string]interface{}); ok {
		if id, ok := key["id"].(string); ok {
			return id, nil
		}
	}

	return "", fmt.Errorf("evolution send text did not return message id: %s", string(respBody))
}

// SendMediaMessage sends a media message via WhatsApp
func (s *EvolutionService) SendMediaMessage(instanceName, phone, mediaType, mediaURL, caption, fileName string) (string, error) {
	phone = NormalizeEvolutionPhone(phone)
	payload := map[string]interface{}{
		"number":    phone,
		"mediatype": mediaType,
		"media":     mediaURL,
		"caption":   caption,
		"fileName":  fileName,
	}

	body, _ := json.Marshal(payload)

	httpReq, err := http.NewRequest("POST", fmt.Sprintf("%s/message/sendMedia/%s", s.cfg.EvolutionAPIURL, instanceName), bytes.NewBuffer(body))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("apikey", s.cfg.EvolutionAPIKey)

	resp, err := s.client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("failed to send media: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", evolutionSendError("media", resp.StatusCode, respBody)
	}

	var result map[string]interface{}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", fmt.Errorf("failed to parse media response: %w", err)
	}

	if key, ok := result["key"].(map[string]interface{}); ok {
		if id, ok := key["id"].(string); ok {
			return id, nil
		}
	}

	return "", fmt.Errorf("evolution send media did not return message id: %s", string(respBody))
}

// SendAudioMessage sends an audio message via WhatsApp
func (s *EvolutionService) SendAudioMessage(instanceName, phone, audioURL string) (string, error) {
	phone = NormalizeEvolutionPhone(phone)
	payload := map[string]interface{}{
		"number": phone,
		"audio":  audioURL,
	}

	body, _ := json.Marshal(payload)

	httpReq, err := http.NewRequest("POST", fmt.Sprintf("%s/message/sendWhatsAppAudio/%s", s.cfg.EvolutionAPIURL, instanceName), bytes.NewBuffer(body))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("apikey", s.cfg.EvolutionAPIKey)

	resp, err := s.client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("failed to send audio: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", evolutionSendError("audio", resp.StatusCode, respBody)
	}

	var result map[string]interface{}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", fmt.Errorf("failed to parse audio response: %w", err)
	}

	if key, ok := result["key"].(map[string]interface{}); ok {
		if id, ok := key["id"].(string); ok {
			return id, nil
		}
	}

	return "", fmt.Errorf("evolution send audio did not return message id: %s", string(respBody))
}

// SendAudioBase64 sends a base64 encoded audio via WhatsApp
func (s *EvolutionService) SendAudioBase64(instanceName, phone, audioBase64 string) (string, error) {
	phone = NormalizeEvolutionPhone(phone)
	// Remove data URI prefix if present (data:audio/ogg;base64,...)
	base64Data := audioBase64
	if len(base64Data) > 30 {
		parts := splitOnce(base64Data, ",")
		if len(parts) == 2 {
			base64Data = parts[1]
		}
	}

	payload := map[string]interface{}{
		"number": phone,
		"audio":  "data:audio/ogg;base64," + base64Data,
	}

	body, _ := json.Marshal(payload)

	httpReq, err := http.NewRequest("POST", fmt.Sprintf("%s/message/sendWhatsAppAudio/%s", s.cfg.EvolutionAPIURL, instanceName), bytes.NewBuffer(body))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("apikey", s.cfg.EvolutionAPIKey)

	resp, err := s.client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("failed to send audio: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", evolutionSendError("audio", resp.StatusCode, respBody)
	}

	var result map[string]interface{}
	json.Unmarshal(respBody, &result)

	if key, ok := result["key"].(map[string]interface{}); ok {
		if id, ok := key["id"].(string); ok {
			return id, nil
		}
	}

	log.Printf("[AUDIO] Send audio response: %s", string(respBody))
	return "", nil
}

// HandleWebhook processes incoming webhook events from Evolution API
func (s *EvolutionService) HandleWebhook(instanceName string, event map[string]interface{}) {
	// Other systems sometimes send an invisible null character; the database
	// refuses it, and the whole message was lost.
	event, _ = CleanTextValues(event).(map[string]interface{})
	eventType, _ := event["event"].(string)
	eventType = normalizeEvolutionEventType(eventType)

	// Evolution API v2.4.0 format detection
	if eventType == "" {
		// Try to detect event type from payload structure
		if _, ok := event["data"].(map[string]interface{}); ok {
			if _, hasKey := event["event"]; !hasKey {
				// Check for message structure
				if _, ok := event["key"]; ok {
					eventType = "messages.upsert"
				}
			}
		}
	}

	log.Printf("[WEBHOOK] Processing event '%s' for instance '%s'", eventType, instanceName)

	switch eventType {
	case "connection.update":
		s.handleConnectionUpdate(instanceName, event)
	case "messages.upsert":
		s.handleMessageUpsert(instanceName, event)
	case "messages.update":
		s.handleMessageUpdate(instanceName, event)
	case "qrcode.updated":
		s.handleQRCodeUpdate(instanceName, event)
	case "presence.update":
		s.handlePresenceUpdate(instanceName, event)
	default:
		log.Printf("[WEBHOOK] Unhandled event: %s for instance: %s", eventType, instanceName)
	}
}

func (s *EvolutionService) handleConnectionUpdate(instanceName string, event map[string]interface{}) {
	data, _ := event["data"].(map[string]interface{})
	state, _ := data["state"].(string)
	if state == "" {
		state, _ = data["connection"].(string)
	}
	if state == "" {
		state, _ = data["status"].(string)
	}
	if state == "" {
		state, _ = event["state"].(string)
	}

	statusPayload := data
	if statusPayload == nil {
		statusPayload = event
	}
	status := mapEvolutionStatus(state, statusPayload)
	if status == "" {
		log.Printf("[WEBHOOK] Ignoring connection update with unknown state for instance %s: state=%q payload=%v", instanceName, state, event)
		return
	}

	var instanceID, companyID, channelID, previousStatus string
	if err := s.db.QueryRow(`
		UPDATE whatsapp_instances current SET status = $1, updated_at = NOW()
		FROM (SELECT id, COALESCE(status, '') AS status FROM whatsapp_instances WHERE instance_name = $2 FOR UPDATE) previous
		WHERE current.id = previous.id
		RETURNING current.id, current.company_id, COALESCE(current.channel_id::text, ''), previous.status
	`, status, instanceName).Scan(&instanceID, &companyID, &channelID, &previousStatus); err != nil {
		log.Printf("[EVOLUTION] failed to update instance %s status: %v", instanceName, err)
	}
	if _, err := s.db.Exec("UPDATE channels SET status = $1, updated_at = NOW() WHERE id = (SELECT channel_id FROM whatsapp_instances WHERE instance_name = $2)", status, instanceName); err != nil {
		log.Printf("[EVOLUTION] failed to update channel status for instance %s: %v", instanceName, err)
	}

	if status == "connected" {
		if _, err := s.db.Exec("UPDATE whatsapp_instances SET connected_at = NOW(), qrcode = NULL WHERE instance_name = $1", instanceName); err != nil {
			log.Printf("[EVOLUTION] failed to set connected_at for instance %s: %v", instanceName, err)
		}
		// Re-apply the webhook event subscription (including PRESENCE_UPDATE)
		// on every (re)connect. The webhook config is otherwise only ever
		// sent once, at instance creation — an instance created before an
		// event type was added to that list (or whose config drifted) would
		// silently never receive it, e.g. the contact's live typing status.
		safe.Go("webhook-sync", func() { s.syncInstanceWebhook(instanceName) })
	}

	// The minute-by-minute check only notices a change of status, and by then
	// it has already changed here.
	if previousStatus == "connected" && status == "disconnected" {
		s.createWhatsAppDownAlert(companyID, instanceID, channelID, instanceName, status)
	}

	if companyID != "" {
		s.wsHub.BroadcastToCompany(companyID, "channel_status", map[string]string{
			"instance_name": instanceName,
			"status":        status,
		})
	}
}

// syncInstanceWebhook re-applies the webhook URL/event subscription for an
// already-existing instance. Best-effort: CreateInstance only sends this
// config once, so an instance created before an event was added to the list
// (or with drifted config) needs this to start receiving it — but a failure
// here must never break the connection flow, just log.
func (s *EvolutionService) syncInstanceWebhook(instanceName string) {
	payload := map[string]interface{}{
		"webhook": s.webhookConfig(instanceName),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[EVOLUTION] failed to marshal webhook sync payload for instance %s: %v", instanceName, err)
		return
	}

	httpReq, err := http.NewRequest("POST", fmt.Sprintf("%s/webhook/set/%s", s.cfg.EvolutionAPIURL, instanceName), bytes.NewBuffer(body))
	if err != nil {
		log.Printf("[EVOLUTION] failed to build webhook sync request for instance %s: %v", instanceName, err)
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("apikey", s.cfg.EvolutionAPIKey)

	resp, err := s.client.Do(httpReq)
	if err != nil {
		log.Printf("[EVOLUTION] failed to sync webhook for instance %s: %v", instanceName, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		log.Printf("[EVOLUTION] webhook sync for instance %s returned status %d: %s", instanceName, resp.StatusCode, string(respBody))
		return
	}
	log.Printf("[EVOLUTION] webhook config synced for instance %s (incl. PRESENCE_UPDATE)", instanceName)
}

func (s *EvolutionService) handleMessageUpsert(instanceName string, event map[string]interface{}) {
	data, _ := event["data"].(map[string]interface{})

	// Get instance info
	var instance models.WhatsAppInstance
	err := s.db.QueryRow(`
		SELECT id, company_id, channel_id FROM whatsapp_instances WHERE instance_name = $1
	`, instanceName).Scan(&instance.ID, &instance.CompanyID, &instance.ChannelID)
	if err != nil {
		log.Printf("Instance not found for webhook: %s", instanceName)
		return
	}

	// Parse message
	key, _ := data["key"].(map[string]interface{})
	fromMe, _ := key["fromMe"].(bool)
	remoteJid, _ := key["remoteJid"].(string)
	messageID, _ := key["id"].(string)

	// WhatsApp is migrating some accounts to a privacy-preserving "@lid"
	// identifier that is NOT the phone number — Baileys/Evolution API still
	// exposes the real phone-based JID alongside it as remoteJidAlt. Without
	// this, a contact who starts replying with a @lid remoteJid gets treated
	// as a brand new contact (matched/created by the wrong "phone", which is
	// really just the lid's digits), splitting into a second conversation:
	// outgoing messages keep going to the original conversation while every
	// reply lands in this new phantom one.
	if strings.Contains(remoteJid, "@lid") {
		if alt, ok := key["remoteJidAlt"].(string); ok && alt != "" && !strings.Contains(alt, "@lid") {
			remoteJid = alt
		}
	}

	// Skip group messages (groups have @g.us in JID)
	if strings.Contains(remoteJid, "@g.us") || strings.Contains(remoteJid, "@broadcast") {
		log.Printf("[WEBHOOK] Skipping group/broadcast message from %s", remoteJid)
		return
	}

	// Extract phone number from JID
	phone := extractPhoneFromJid(remoteJid)
	if phone == "" {
		return
	}

	// Extract message content
	message, _ := data["message"].(map[string]interface{})
	if fromMe {
		if !strings.Contains(remoteJid, "@lid") {
			s.handlePhoneReply(instance.CompanyID, instance.ChannelID, instanceName, phone, messageID, message)
		}
		return
	}
	// From here to the stored message, one at a time per customer.
	defer s.senders.lock(instance.CompanyID, phone)()
	if s.isMessageAlreadyStored(instance.CompanyID, messageID) {
		log.Printf("[WEBHOOK] Skipping already-stored message %s from instance %s", messageID, instanceName)
		return
	}
	msgType, content, mediaURL := extractMessageContent(message)
	mediaFilename := extractMessageFilename(message, msgType)

	// WhatsApp also pushes events that are not messages an attendant can
	// read: reactions, deletions, edits, poll updates and protocol/system
	// payloads. extractMessageContent reports every one of those as empty
	// text, and persisting them showed the contact sending a blank bubble
	// plus a phantom attachment preview in the conversation list for
	// something they never sent. Checked before touching the contact and the
	// conversation: a reaction used to open an empty conversation.
	if msgType == "text" && content == "" && mediaURL == "" {
		log.Printf("[WEBHOOK] Skipping non-renderable event %s from %s on %s (payload: %s)", messageID, phone, instanceName, messagePayloadKeys(message))
		return
	}

	// Get or create contact
	contactID := s.getOrCreateContact(instance.CompanyID, phone, data, instanceName)
	if contactID == "" {
		log.Printf("[WEBHOOK] Skipping message: failed to get or create contact for phone %s", phone)
		return
	}
	var isBlocked bool
	if err := s.db.QueryRow("SELECT is_blocked FROM contacts WHERE id = $1 AND company_id = $2", contactID, instance.CompanyID).Scan(&isBlocked); err == nil && isBlocked {
		log.Printf("[WEBHOOK] Ignoring message from blocked contact %s", contactID)
		return
	}

	// Get or create conversation
	conversationID := s.getOrCreateConversation(instance.CompanyID, contactID, instance.ChannelID)
	if conversationID == "" {
		log.Printf("[WEBHOOK] Skipping message: failed to get or create conversation for contact %s", contactID)
		return
	}

	s.importCampaignMessages(instance.CompanyID, contactID, conversationID)

	log.Printf("[WEBHOOK] Incoming message for conversation %s from %s on %s: type=%s content=%q", conversationID, phone, instanceName, msgType, content)

	// Save message
	msgID := uuid.New().String()
	_, err = s.db.Exec(`
		INSERT INTO messages (id, conversation_id, company_id, sender_type, sender_id, content, message_type, media_url, media_filename, external_id, status)
		VALUES ($1, $2, $3, 'contact', $4, $5, $6, $7, NULLIF($8, ''), $9, 'delivered')
	`, msgID, conversationID, instance.CompanyID, contactID, content, msgType, mediaURL, mediaFilename, messageID)
	if err != nil {
		log.Printf("Failed to save message: %v", err)
		return
	}

	// Eagerly fetch and save the media to our own disk instead of leaving it
	// pointing at WhatsApp's encrypted CDN URL, which Evolution API can only
	// decrypt for a limited time after receipt — waiting until an attendant
	// happens to open the conversation to fetch it on demand means it can
	// already be gone by then ("mídia indisponível").
	if mediaURL != "" {
		safe.Go("media-download", func() { s.downloadAndSaveIncomingMedia(msgID, instanceName, msgType) })
	}

	// Update conversation. WhatsApp media messages without a caption arrive
	// with an empty content — audio always does, since it has no caption
	// field at all — so a plain truncatePreview(content, 100) stored an
	// empty preview, which the sidebar then rendered as "Sem mensagens"
	// instead of indicating there's actually an audio/image/video/document
	// waiting to be opened.
	preview := messagePreview(content, msgType)
	if _, err := s.db.Exec(`
		UPDATE conversations SET last_message_at = NOW(), last_message_preview = $1, unread_count = unread_count + 1, updated_at = NOW()
		WHERE id = $2
	`, preview, conversationID); err != nil {
		log.Printf("[EVOLUTION] failed to update conversation %s preview: %v", conversationID, err)
	}

	// Broadcast via WebSocket. media_url here must be a signed path the
	// frontend can actually fetch — the raw value is still WhatsApp's
	// encrypted CDN URL at this point (the eager download above runs in the
	// background and hasn't necessarily finished yet), which the browser
	// can't load directly. Without this, a live-received image/audio/video/
	// document showed as unavailable until the next full page load, which
	// re-fetches messages via REST and gets a properly signed path there.
	broadcastMediaURL := mediaURL
	if mediaURL != "" {
		broadcastMediaURL = SignedMediaPath(msgID, instance.CompanyID, s.cfg.JWTSecret, time.Now().Add(5*time.Minute))
	}
	s.wsHub.BroadcastToCompany(instance.CompanyID, websocket.EventNewMessage, map[string]interface{}{
		"id":              msgID,
		"conversation_id": conversationID,
		"sender_type":     "contact",
		"content":         content,
		// The message bubble itself only ever shows `content` (left empty
		// for audio, often empty for image/video too), but the sidebar's
		// live preview update falls back to a generic frontend-side label
		// when content is blank — which doesn't match the specific "🎵
		// Áudio"/"📷 Imagem" label that a page reload shows (computed from
		// this same `preview` value, already stored on the conversation).
		// Sending it here too keeps the live update and the post-reload
		// value identical instead of only converging once the page reloads.
		"preview":        preview,
		"message_type":   msgType,
		"media_url":      broadcastMediaURL,
		"media_filename": mediaFilename,
		"created_at":     time.Now(),
	})

	s.wsHub.BroadcastToCompany(instance.CompanyID, websocket.EventConversationUpdate, map[string]interface{}{
		"id":                   conversationID,
		"last_message_preview": preview,
		"last_message_at":      time.Now(),
	})

	s.markCampaignReply(instance.CompanyID, contactID)

	if CompanySuspended(s.db, instance.CompanyID) {
		return
	}

	// Trigger bot if applicable (only for contact messages)
	if s.glpiFlow != nil {
		glpiConversationID := s.glpiFlow.ActiveConversationForMessage(instance.CompanyID, conversationID, contactID)
		if glpiConversationID != "" {
			safe.Go("glpi-flow", func() {
				s.glpiFlow.HandleGLPIMessage(instance.CompanyID, glpiConversationID, contactID, instanceName, phone, content)
			})
			return
		}
	}

	if s.botEngine != nil {
		channelID := ""
		if instance.ChannelID != nil {
			channelID = *instance.ChannelID
		}
		safe.Go("bot-trigger", func() {
			s.botEngine.TriggerBot(instance.CompanyID, conversationID, contactID, channelID, content, instanceName, phone)
		})
	}
}

func (s *EvolutionService) handleMessageUpdate(instanceName string, event map[string]interface{}) {
	data, _ := event["data"].(map[string]interface{})

	// v2.4.0 format: data may contain key directly or nested
	var messageID string
	var status string

	// Try nested format
	if key, ok := data["key"].(map[string]interface{}); ok {
		messageID, _ = key["id"].(string)
	}

	// Try direct format (v2.4.0)
	if messageID == "" {
		if id, ok := data["id"].(string); ok {
			messageID = id
		}
		if keyData, ok := data["keyId"].(string); ok {
			messageID = keyData
		}
	}

	if messageID == "" {
		log.Printf("[WEBHOOK] Message update: no message ID found")
		return
	}

	// Determine status
	if update, ok := data["update"].(map[string]interface{}); ok {
		status = mapMessageStatus(update["status"])
	}
	if status == "" {
		status = mapMessageStatus(data["status"])
	}

	if status == "" {
		return
	}

	log.Printf("[WEBHOOK] Message status update: %s -> %s", messageID, status)

	// Update in database. Webhooks arrive out of order, so the status only
	// moves forward: "delivered" after "read" is old news.
	result, err := s.db.Exec("UPDATE messages SET status = $1::text WHERE external_id = $2 AND "+messageStatusAdvances, status, messageID)
	if err != nil {
		log.Printf("[EVOLUTION] failed to update message %s status: %v", messageID, err)
		return
	}
	s.updateCampaignMessageStatus(messageID, status)
	if changed, _ := result.RowsAffected(); changed == 0 {
		return
	}

	// Broadcast status update via WebSocket
	var companyID, conversationID string
	s.db.QueryRow("SELECT company_id, conversation_id FROM messages WHERE external_id = $1", messageID).Scan(&companyID, &conversationID)

	if companyID != "" {
		s.wsHub.BroadcastToCompany(companyID, websocket.EventMessageStatus, map[string]interface{}{
			"external_id":     messageID,
			"conversation_id": conversationID,
			"status":          status,
		})
	}
}

// messageStatusAdvances expects the new status in $1.
const messageStatusAdvances = `CASE $1::text
	WHEN 'read' THEN COALESCE(status, '') <> 'read'
	WHEN 'delivered' THEN COALESCE(status, '') NOT IN ('read', 'delivered')
	ELSE COALESCE(status, '') NOT IN ('read', 'delivered', 'failed')
END`

// mapMessageStatus accepts the names and the numbers WhatsApp uses for them:
// 0 error, 1 pending, 2 reached the server, 3 delivered, 4 read, 5 played.
func mapMessageStatus(value interface{}) string {
	switch status := value.(type) {
	case string:
		switch strings.ToUpper(status) {
		case "ERROR", "FAILED":
			return "failed"
		case "DELIVERY_ACK", "DELIVERED":
			return "delivered"
		case "READ", "PLAYED":
			return "read"
		}
	case float64:
		switch int(status) {
		case 0:
			return "failed"
		case 3:
			return "delivered"
		case 4, 5:
			return "read"
		}
	}
	return ""
}

func (s *EvolutionService) updateCampaignMessageStatus(externalID, status string) {
	var campaignID, campaignContactID string
	err := s.db.QueryRow(`
		UPDATE campaign_contact_messages
		SET status = $1::text, updated_at = NOW()
		WHERE external_id = $2 AND `+messageStatusAdvances+`
		RETURNING campaign_id, campaign_contact_id
	`, status, externalID).Scan(&campaignID, &campaignContactID)
	if err != nil {
		return
	}

	_, _ = s.db.Exec(`
		UPDATE campaign_contacts cc
		SET status = CASE
				WHEN EXISTS (
					SELECT 1 FROM campaign_contact_messages ccm
					WHERE ccm.campaign_contact_id = cc.id AND ccm.status = 'read'
				) THEN 'read'
				WHEN EXISTS (
					SELECT 1 FROM campaign_contact_messages ccm
					WHERE ccm.campaign_contact_id = cc.id AND ccm.status = 'delivered'
				) THEN 'delivered'
				WHEN cc.status = 'sent' AND NOT EXISTS (
					SELECT 1 FROM campaign_contact_messages ccm
					WHERE ccm.campaign_contact_id = cc.id AND ccm.status <> 'failed'
				) THEN 'failed'
				ELSE cc.status
			END,
			error_message = CASE
				WHEN cc.status = 'sent' AND NOT EXISTS (
					SELECT 1 FROM campaign_contact_messages ccm
					WHERE ccm.campaign_contact_id = cc.id AND ccm.status <> 'failed'
				) THEN 'O WhatsApp não conseguiu entregar a mensagem'
				ELSE cc.error_message
			END,
			delivered_at = CASE
				WHEN delivered_at IS NULL AND EXISTS (
					SELECT 1 FROM campaign_contact_messages ccm
					WHERE ccm.campaign_contact_id = cc.id AND ccm.status IN ('delivered', 'read')
				) THEN NOW()
				ELSE delivered_at
			END,
			read_at = CASE
				WHEN read_at IS NULL AND EXISTS (
					SELECT 1 FROM campaign_contact_messages ccm
					WHERE ccm.campaign_contact_id = cc.id AND ccm.status = 'read'
				) THEN NOW()
				ELSE read_at
			END
		WHERE cc.id = $1 AND cc.status NOT IN ('failed', 'replied')
	`, campaignContactID)

	s.refreshCampaignCounters(campaignID)
}

func (s *EvolutionService) refreshCampaignCounters(campaignID string) {
	_, _ = s.db.Exec(`
		UPDATE campaigns c
		SET total_contacts = stats.total_contacts,
			sent_count = stats.sent_count,
			delivered_count = stats.delivered_count,
			read_count = stats.read_count,
			replied_count = stats.replied_count,
			failed_count = stats.failed_count,
			updated_at = NOW()
		FROM (
			SELECT campaign_id,
				   COUNT(*)::int AS total_contacts,
				   COUNT(*) FILTER (WHERE status IN ('sent', 'delivered', 'read', 'replied'))::int AS sent_count,
				   COUNT(*) FILTER (WHERE status IN ('delivered', 'read', 'replied'))::int AS delivered_count,
				   COUNT(*) FILTER (WHERE status IN ('read', 'replied'))::int AS read_count,
				   COUNT(*) FILTER (WHERE status = 'replied')::int AS replied_count,
				   COUNT(*) FILTER (WHERE status = 'failed')::int AS failed_count
			FROM campaign_contacts
			WHERE campaign_id = $1
			GROUP BY campaign_id
		) stats
		WHERE c.id = stats.campaign_id
	`, campaignID)
}

func (s *EvolutionService) handleQRCodeUpdate(instanceName string, event map[string]interface{}) {
	data, _ := event["data"].(map[string]interface{})
	base64 := extractEvolutionQRCode(data)
	if base64 == "" {
		log.Printf("[WEBHOOK] Ignoring QR update without base64 for instance %s", instanceName)
		return
	}

	if _, err := s.db.Exec("UPDATE whatsapp_instances SET qrcode = $1, status = 'qr_code', updated_at = NOW() WHERE instance_name = $2", base64, instanceName); err != nil {
		log.Printf("[EVOLUTION] failed to save QR code for instance %s: %v", instanceName, err)
	}

	var companyID string
	s.db.QueryRow("SELECT company_id FROM whatsapp_instances WHERE instance_name = $1", instanceName).Scan(&companyID)

	if companyID != "" {
		s.wsHub.BroadcastToCompany(companyID, "qrcode_update", map[string]string{
			"instance_name": instanceName,
			"qrcode":        base64,
		})
	}
}

func (s *EvolutionService) handlePresenceUpdate(instanceName string, event map[string]interface{}) {
	data, _ := event["data"].(map[string]interface{})

	// Extract participant JID
	participant, _ := data["id"].(string)
	if participant == "" {
		participant, _ = data["participant"].(string)
	}

	presence, _ := data["presence"].(string)
	// presence can be: "composing", "recording", "paused", "available", "unavailable"

	phone := extractPhoneFromJid(participant)
	if phone == "" {
		return
	}

	// Get company ID
	var companyID string
	s.db.QueryRow("SELECT company_id FROM whatsapp_instances WHERE instance_name = $1", instanceName).Scan(&companyID)
	if companyID == "" {
		return
	}

	// Find contact and their active conversation
	var conversationID string
	contactID, found := FindContactIDByPhone(s.db, companyID, phone)
	if !found {
		return
	}
	s.db.QueryRow("SELECT id FROM conversations WHERE company_id = $1 AND contact_id = $2 AND status != 'resolved' ORDER BY created_at DESC LIMIT 1", companyID, contactID).Scan(&conversationID)

	isTyping := presence == "composing" || presence == "recording"

	s.wsHub.BroadcastToCompany(companyID, "typing", map[string]interface{}{
		"conversation_id": conversationID,
		"contact_phone":   phone,
		"is_typing":       isTyping,
		"is_recording":    presence == "recording",
	})
}

func (s *EvolutionService) getOrCreateContact(companyID, phone string, data map[string]interface{}, instanceName string) string {
	phone = NormalizeEvolutionPhone(phone)
	contactID, found := FindContactIDByPhone(s.db, companyID, phone)
	if found {
		log.Printf("[CONTACT] Found existing contact %s for phone %s", contactID, phone)
		// If no avatar yet, fetch in background
		var avatarURL *string
		s.db.QueryRow("SELECT avatar_url FROM contacts WHERE id = $1", contactID).Scan(&avatarURL)
		if avatarURL == nil || *avatarURL == "" {
			safe.Go("contact-photo", func() { s.fetchAndSaveContactPhoto(instanceName, phone, contactID) })
		}
		return contactID
	}

	// Extract name from push name
	pushName := phone
	if pn, ok := data["pushName"].(string); ok && pn != "" {
		pushName = pn
	}

	contactID = uuid.New().String()
	if _, err := s.db.Exec(`
		INSERT INTO contacts (id, company_id, name, phone, origin)
		VALUES ($1, $2, $3, $4, 'whatsapp')
	`, contactID, companyID, pushName, phone); err != nil {
		// Two webhooks for the same brand new contact race here: both miss
		// the lookup above, then the (phone, company_id) unique index
		// rejects whichever insert loses. Giving up meant the caller
		// dropped that message permanently, so take the winner's row.
		if existing, found := FindContactIDByPhone(s.db, companyID, phone); found {
			log.Printf("[CONTACT] Lost insert race for phone %s, using contact %s", phone, existing)
			return existing
		}
		log.Printf("[CONTACT] failed to create contact for phone %s: %v", phone, err)
		return ""
	}

	log.Printf("[CONTACT] Created new contact %s for phone %s", contactID, phone)

	// Fetch profile photo in background
	safe.Go("contact-photo", func() { s.fetchAndSaveContactPhoto(instanceName, phone, contactID) })

	return contactID
}

func (s *EvolutionService) fetchAndSaveContactPhoto(instanceName, phone, contactID string) {
	if instanceName == "" {
		return
	}
	_, err := s.SyncContactPhoto(instanceName, phone, contactID)
	if err != nil {
		log.Printf("[PHOTO] Could not fetch photo for %s: %v", phone, err)
	}
}

func (s *EvolutionService) getOrCreateConversation(companyID, contactID string, channelID *string) string {
	var conversationID string
	var lookupErr error

	// First, try to find an active conversation for this contact in the same channel.
	// Different WhatsApp instances/channels must not steal each other's waiting bot execution.
	if channelID != nil && *channelID != "" {
		err := s.db.QueryRow(`
			SELECT id FROM conversations
			WHERE company_id = $1
				AND contact_id = $2
				AND channel_id = $3
				AND status IN ('open', 'pending', 'in_progress')
			ORDER BY last_message_at DESC NULLS LAST, created_at DESC
			LIMIT 1
		`, companyID, contactID, *channelID).Scan(&conversationID)
		if err == nil {
			log.Printf("[CONVERSATION] Found existing conversation %s for contact %s on channel %s", conversationID, contactID, *channelID)
			return conversationID
		}
		lookupErr = err
	} else {
		err := s.db.QueryRow(`
			SELECT id FROM conversations
			WHERE company_id = $1
				AND contact_id = $2
				AND channel_id IS NULL
				AND status IN ('open', 'pending', 'in_progress')
			ORDER BY last_message_at DESC NULLS LAST, created_at DESC
			LIMIT 1
		`, companyID, contactID).Scan(&conversationID)
		if err == nil {
			log.Printf("[CONVERSATION] Found existing conversation %s for contact %s without channel", conversationID, contactID)
			return conversationID
		}
		lookupErr = err
	}

	// Only "nothing matched" means there is no conversation yet. Treating any
	// error the same way meant a transient database hiccup silently started a
	// second chat for a contact who already had one, splitting their history.
	if !errors.Is(lookupErr, sql.ErrNoRows) {
		log.Printf("[CONVERSATION] lookup failed for contact %s, not creating a duplicate: %v", contactID, lookupErr)
		return ""
	}

	// No active conversation found, create a new one
	conversationID = uuid.New().String()
	var err error
	if channelID != nil {
		_, err = s.db.Exec(`
			INSERT INTO conversations (id, company_id, contact_id, channel_id, status, last_message_at)
			VALUES ($1, $2, $3, $4, 'open', NOW())
		`, conversationID, companyID, contactID, *channelID)
	} else {
		_, err = s.db.Exec(`
			INSERT INTO conversations (id, company_id, contact_id, status, last_message_at)
			VALUES ($1, $2, $3, 'open', NOW())
		`, conversationID, companyID, contactID)
	}
	if err != nil {
		log.Printf("[CONVERSATION] failed to create conversation for contact %s: %v", contactID, err)
		return ""
	}

	ApplyConversationSLA(s.db, companyID, conversationID)
	log.Printf("[CONVERSATION] Created new conversation %s for contact %s", conversationID, contactID)
	return conversationID
}

// GetInstances returns all instances for a company
func (s *EvolutionService) GetInstances(companyID string) ([]models.WhatsAppInstance, error) {
	rows, err := s.db.Query(`
		SELECT id, company_id, channel_id, instance_name, instance_id, token,
		       COALESCE(status, 'disconnected'),
		       phone_number, webhook_url, connected_at,
		       last_status_check_at, last_status_error, disconnected_alerted_at,
		       COALESCE(created_at, NOW()), COALESCE(updated_at, NOW())
		FROM whatsapp_instances
		WHERE company_id = $1
		ORDER BY COALESCE(created_at, NOW()) DESC
	`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var instances []models.WhatsAppInstance
	for rows.Next() {
		var inst models.WhatsAppInstance
		err := rows.Scan(&inst.ID, &inst.CompanyID, &inst.ChannelID, &inst.InstanceName,
			&inst.InstanceID, &inst.Token, &inst.Status, &inst.PhoneNumber,
			&inst.WebhookURL, &inst.ConnectedAt, &inst.LastStatusCheckAt, &inst.LastStatusError,
			&inst.DisconnectedAlertedAt, &inst.CreatedAt, &inst.UpdatedAt)
		if err != nil {
			continue
		}
		instances = append(instances, inst)
	}

	return instances, nil
}

// Helper functions
func normalizeEvolutionEventType(eventType string) string {
	eventType = strings.ToLower(strings.TrimSpace(eventType))
	eventType = strings.ReplaceAll(eventType, "_", ".")
	return eventType
}

func extractEvolutionQRCode(payload map[string]interface{}) string {
	if payload == nil {
		return ""
	}
	if base64, ok := payload["base64"].(string); ok && base64 != "" {
		return base64
	}
	if qrcode, ok := payload["qrcode"].(map[string]interface{}); ok {
		if base64, ok := qrcode["base64"].(string); ok && base64 != "" {
			return base64
		}
	}
	if data, ok := payload["data"].(map[string]interface{}); ok {
		if base64 := extractEvolutionQRCode(data); base64 != "" {
			return base64
		}
	}
	return ""
}

func (s *EvolutionService) getStoredInstanceStatus(instanceName string) string {
	var status string
	if err := s.db.QueryRow("SELECT COALESCE(status, 'disconnected') FROM whatsapp_instances WHERE instance_name = $1", instanceName).Scan(&status); err == nil && status != "" {
		return status
	}
	return "disconnected"
}

func mapEvolutionStatus(state string, payload map[string]interface{}) string {
	state = strings.ToLower(strings.TrimSpace(state))
	switch state {
	case "open", "connected":
		return "connected"
	case "connecting", "pending", "qr", "qrcode", "qr_code":
		return "connecting"
	case "close", "closed":
		if isEvolutionLogout(payload) {
			return "disconnected"
		}
		return ""
	case "disconnected", "logout", "loggedout", "logged_out":
		return "disconnected"
	default:
		return ""
	}
}

func isEvolutionLogout(payload map[string]interface{}) bool {
	raw, _ := json.Marshal(payload)
	text := strings.ToLower(string(raw))
	return strings.Contains(text, "loggedout") ||
		strings.Contains(text, "logged_out") ||
		strings.Contains(text, "logout") ||
		strings.Contains(text, `"statuscode":401`) ||
		strings.Contains(text, `"statusreason":401`) || // Evolution v2
		strings.Contains(text, `"code":401`)
}

func extractPhoneFromJid(jid string) string {
	// JID format: 5511999999999@s.whatsapp.net
	if len(jid) == 0 {
		return ""
	}
	parts := splitJid(jid)
	if len(parts) > 0 {
		return parts[0]
	}
	return ""
}

func splitJid(jid string) []string {
	result := []string{}
	current := ""
	for _, c := range jid {
		if c == '@' {
			result = append(result, current)
			current = ""
		} else {
			current += string(c)
		}
	}
	if current != "" {
		result = append(result, current)
	}
	return result
}

// messagePayloadKeys names the fields of an unhandled WhatsApp payload so a
// skipped event can be identified in the logs without dumping its contents.
func messagePayloadKeys(message map[string]interface{}) string {
	if len(message) == 0 {
		return "empty"
	}
	keys := make([]string, 0, len(message))
	for key := range message {
		keys = append(keys, key)
	}
	return strings.Join(keys, ",")
}

// messageEnvelopes are the wrappers WhatsApp nests a real payload inside.
// Left wrapped, a disappearing or view-once photo looks contentless and gets
// dropped as a non-renderable event instead of reaching the attendant.
var messageEnvelopes = []string{
	"ephemeralMessage",
	"viewOnceMessage",
	"viewOnceMessageV2",
	"viewOnceMessageV2Extension",
	"documentWithCaptionMessage",
}

func unwrapMessageEnvelope(message map[string]interface{}) map[string]interface{} {
	// Envelopes can nest (an ephemeral chat carrying view-once media), but
	// only a few levels deep — the bound just stops a malformed payload from
	// looping.
	for depth := 0; depth < 4; depth++ {
		unwrapped := false
		for _, envelope := range messageEnvelopes {
			wrapper, ok := message[envelope].(map[string]interface{})
			if !ok {
				continue
			}
			inner, ok := wrapper["message"].(map[string]interface{})
			if !ok || len(inner) == 0 {
				continue
			}
			message = inner
			unwrapped = true
			break
		}
		if !unwrapped {
			break
		}
	}
	return message
}

func extractMessageContent(message map[string]interface{}) (msgType, content, mediaURL string) {
	if message == nil {
		return "text", "", ""
	}
	message = unwrapMessageEnvelope(message)

	if conv, ok := message["conversation"].(string); ok {
		return "text", conv, ""
	}

	if ext, ok := message["extendedTextMessage"].(map[string]interface{}); ok {
		text, _ := ext["text"].(string)
		return "text", text, ""
	}

	if content := extractInteractiveResponseContent(message); content != "" {
		return "text", content, ""
	}

	if img, ok := message["imageMessage"].(map[string]interface{}); ok {
		caption, _ := img["caption"].(string)
		url, _ := img["url"].(string)
		mimetype, _ := img["mimetype"].(string)
		if strings.Contains(strings.ToLower(mimetype), "gif") {
			return "gif", caption, url
		}
		return "image", caption, url
	}

	if audio, ok := message["audioMessage"].(map[string]interface{}); ok {
		url, _ := audio["url"].(string)
		return "audio", "", url
	}

	video, ok := message["videoMessage"].(map[string]interface{})
	if !ok {
		video, ok = message["ptvMessage"].(map[string]interface{}) // the round ones
	}
	if ok {
		caption, _ := video["caption"].(string)
		url, _ := video["url"].(string)
		if gifPlayback, _ := video["gifPlayback"].(bool); gifPlayback {
			return "gif", caption, url
		}
		return "video", caption, url
	}

	if doc, ok := message["documentMessage"].(map[string]interface{}); ok {
		url, _ := doc["url"].(string)
		return "document", firstNonEmptyString(doc, "caption", "fileName"), url
	}

	if sticker, ok := message["stickerMessage"].(map[string]interface{}); ok {
		url, _ := sticker["url"].(string)
		mimetype, _ := sticker["mimetype"].(string)
		if strings.Contains(strings.ToLower(mimetype), "gif") {
			return "gif", "", url
		}
		return "sticker", "", url
	}

	return "text", describeSpecialMessage(message), ""
}

// extractMessageFilename keeps a document's display name separate from its
// optional caption. Earlier versions stored the filename in content, which
// made the chat show a generic “Documento” card plus a second filename line.
func extractMessageFilename(message map[string]interface{}, msgType string) string {
	if msgType != "document" || message == nil {
		return ""
	}
	message = unwrapMessageEnvelope(message)
	doc, ok := message["documentMessage"].(map[string]interface{})
	if !ok {
		return ""
	}
	fileName, _ := doc["fileName"].(string)
	return strings.TrimSpace(fileName)
}

func extractInteractiveResponseContent(message map[string]interface{}) string {
	if response, ok := message["buttonsResponseMessage"].(map[string]interface{}); ok {
		return firstNonEmptyString(response, "selectedButtonId", "selectedDisplayText", "displayText")
	}

	if response, ok := message["templateButtonReplyMessage"].(map[string]interface{}); ok {
		return firstNonEmptyString(response, "selectedId", "selectedDisplayText", "displayText")
	}

	if response, ok := message["listResponseMessage"].(map[string]interface{}); ok {
		if reply, ok := response["singleSelectReply"].(map[string]interface{}); ok {
			if value := firstNonEmptyString(reply, "selectedRowId", "title", "description"); value != "" {
				return value
			}
		}
		return firstNonEmptyString(response, "title", "description")
	}

	if response, ok := message["interactiveResponseMessage"].(map[string]interface{}); ok {
		if body, ok := response["body"].(map[string]interface{}); ok {
			if value := firstNonEmptyString(body, "text"); value != "" {
				return value
			}
		}
		if native, ok := response["nativeFlowResponseMessage"].(map[string]interface{}); ok {
			// paramsJson holds the chosen option; "name" is only the kind of
			// button ("quick_reply"), which no menu recognises.
			if rawParams := firstNonEmptyString(native, "paramsJson"); rawParams != "" {
				var params map[string]interface{}
				if err := json.Unmarshal([]byte(rawParams), &params); err == nil {
					if value := firstNonEmptyString(params, "id", "selectedId", "selectedRowId", "display_text", "title"); value != "" {
						return value
					}
				}
			}
			if value := firstNonEmptyString(native, "name"); value != "" {
				return value
			}
		}
	}

	return ""
}

func firstNonEmptyString(data map[string]interface{}, keys ...string) string {
	for _, key := range keys {
		if value, ok := data[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// isMessageAlreadyStored reports whether this WhatsApp message id is already
// in the database for this tenant, covering both the echo of a message we
// sent ourselves and a redelivery of one we received.
//
// It used to only match messages we sent, so when Evolution replayed an
// inbound webhook — which it does on retry — the message was inserted a
// second time, bumping the unread count and firing the bot flow again.
// Scoping by company also keeps one tenant's ids from masking another's.
func (s *EvolutionService) isMessageAlreadyStored(companyID, messageID string) bool {
	if strings.TrimSpace(messageID) == "" {
		return false
	}

	var exists bool
	err := s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1
			FROM messages
			WHERE company_id = $1 AND external_id = $2
		)
	`, companyID, messageID).Scan(&exists)
	return err == nil && exists
}

func splitOnce(s, sep string) []string {
	for i := range s {
		if i+len(sep) <= len(s) && s[i:i+len(sep)] == sep {
			return []string{s[:i], s[i+len(sep):]}
		}
	}
	return []string{s}
}
