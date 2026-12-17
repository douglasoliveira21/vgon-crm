package services

import (
	"database/sql"
	"encoding/json"
	"log"
	"time"

	"github.com/evocrm/backend/internal/safe"
	"github.com/google/uuid"
)

func (s *EvolutionService) StartWhatsAppInstanceMonitor() {
	ticker := time.NewTicker(1 * time.Minute)
	go func() {
		for range ticker.C {
			safe.Run("instance-monitor", s.monitorWhatsAppInstances)
		}
	}()
}

// SyncConnectedInstanceWebhooks re-applies the webhook event subscription
// (see syncInstanceWebhook) for every already-connected WhatsApp instance.
// The webhook config is otherwise only ever sent once, at instance creation,
// so an instance connected before an event type (e.g. PRESENCE_UPDATE, used
// for the live "contact is typing" indicator) was added to that list would
// never pick it up until its next reconnect — this runs once at server
// startup so already-running instances are fixed immediately instead of
// waiting for their session to drop and reconnect on its own.
func (s *EvolutionService) SyncConnectedInstanceWebhooks() {
	rows, err := s.db.Query(`SELECT instance_name FROM whatsapp_instances WHERE status = 'connected' AND COALESCE(instance_name, '') <> ''`)
	if err != nil {
		log.Printf("[EVOLUTION] failed to list connected instances for webhook sync: %v", err)
		return
	}
	defer rows.Close()

	var instanceNames []string
	for rows.Next() {
		var instanceName string
		if err := rows.Scan(&instanceName); err == nil {
			instanceNames = append(instanceNames, instanceName)
		}
	}

	for _, instanceName := range instanceNames {
		safe.Go("webhook-sync", func() { s.syncInstanceWebhook(instanceName) })
	}
}

func (s *EvolutionService) monitorWhatsAppInstances() {
	rows, err := s.db.Query(`
		SELECT id, company_id, COALESCE(channel_id::text, ''), instance_name, COALESCE(status, 'disconnected')
		FROM whatsapp_instances
		WHERE COALESCE(instance_name, '') <> ''
	`)
	if err != nil {
		log.Printf("[WHATSAPP_MONITOR] failed to list instances: %v", err)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var id, companyID, channelID, instanceName, previousStatus string
		if err := rows.Scan(&id, &companyID, &channelID, &instanceName, &previousStatus); err != nil {
			continue
		}

		status, err := s.GetConnectionStatus(instanceName)
		if err != nil {
			status = "error"
			_, _ = s.db.Exec(`
				UPDATE whatsapp_instances
				SET status = 'error', last_status_check_at = NOW(), last_status_error = $1, updated_at = NOW()
				WHERE id = $2
			`, err.Error(), id)
			if channelID != "" {
				_, _ = s.db.Exec("UPDATE channels SET status = 'error', updated_at = NOW() WHERE id = $1", channelID)
			}
			log.Printf("[WHATSAPP_MONITOR] failed to check %s: %v", instanceName, err)
		} else {
			_, _ = s.db.Exec(`
				UPDATE whatsapp_instances
				SET last_status_check_at = NOW(),
					last_status_error = NULL,
					last_known_connected_at = CASE WHEN $1 = 'connected' THEN NOW() ELSE last_known_connected_at END,
					disconnected_alerted_at = CASE WHEN $1 = 'connected' THEN NULL ELSE disconnected_alerted_at END,
					updated_at = NOW()
				WHERE id = $2
			`, status, id)
			if status == "connected" {
				s.clearWhatsAppDownAlert(companyID, instanceName)
			}
		}

		if previousStatus == "connected" && status != "connected" {
			s.createWhatsAppDownAlert(companyID, id, channelID, instanceName, status)
		}
	}
}

const whatsAppDownTitle = "Instância WhatsApp desconectada"

func whatsAppDownText(instanceName string) string {
	return "A instância " + instanceName + " saiu do status conectado."
}

// clearWhatsAppDownAlert takes the notice down once the number is back, or
// before a newer one replaces it.
func (s *EvolutionService) clearWhatsAppDownAlert(companyID, instanceName string) {
	if _, err := s.db.Exec(`
		DELETE FROM internal_announcements WHERE company_id = $1 AND title = $2 AND POSITION($3 IN content) = 1
	`, companyID, whatsAppDownTitle, whatsAppDownText(instanceName)); err != nil {
		log.Printf("[WHATSAPP_MONITOR] failed to clear the alert of %s: %v", instanceName, err)
	}
}

func (s *EvolutionService) createWhatsAppDownAlert(companyID, instanceID, channelID, instanceName, status string) {
	var alreadyAlerted sql.NullTime
	_ = s.db.QueryRow("SELECT disconnected_alerted_at FROM whatsapp_instances WHERE id = $1", instanceID).Scan(&alreadyAlerted)
	if alreadyAlerted.Valid && time.Since(alreadyAlerted.Time) < 30*time.Minute {
		return
	}

	var authorID string
	err := s.db.QueryRow(`
		SELECT id
		FROM users
		WHERE company_id = $1 AND COALESCE(is_active, true) = true
		ORDER BY created_at ASC
		LIMIT 1
	`, companyID).Scan(&authorID)
	if err != nil || authorID == "" {
		return
	}

	s.clearWhatsAppDownAlert(companyID, instanceName)
	title := whatsAppDownTitle
	content := whatsAppDownText(instanceName) + " Status atual: " + status + "."
	announcementID := uuid.New().String()
	_, _ = s.db.Exec(`
		INSERT INTO internal_announcements (id, company_id, author_id, title, content, priority, target_type, is_pinned, expires_at)
		VALUES ($1, $2, $3, $4, $5, 'urgent', 'all', true, NOW() + INTERVAL '7 days')
	`, announcementID, companyID, authorID, title, content)

	metadata, _ := json.Marshal(map[string]string{
		"instance_id":   instanceID,
		"instance_name": instanceName,
		"channel_id":    channelID,
		"status":        status,
	})
	_, _ = s.db.Exec(`
		INSERT INTO audit_logs (id, company_id, user_id, action, entity_type, entity_id, metadata, created_at)
		VALUES ($1, $2, NULL, 'whatsapp.instance.down', 'whatsapp_instance', $3, $4::jsonb, NOW())
	`, uuid.New().String(), companyID, instanceID, string(metadata))

	_, _ = s.db.Exec("UPDATE whatsapp_instances SET disconnected_alerted_at = NOW() WHERE id = $1", instanceID)
	s.wsHub.BroadcastToCompany(companyID, "operational_alert", map[string]interface{}{
		"type":          "whatsapp_instance_down",
		"title":         title,
		"content":       content,
		"instance_id":   instanceID,
		"instance_name": instanceName,
		"status":        status,
	})
}
