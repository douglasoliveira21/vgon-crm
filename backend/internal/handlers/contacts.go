package handlers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/evocrm/backend/internal/safe"
	"github.com/evocrm/backend/internal/services"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

func GetDuplicateContacts(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		rows, err := svc.DB.Query(`
			WITH normalized AS (
				SELECT id, name, phone, email,
					NULLIF(`+services.PhoneKeySQL("phone")+`, '') AS normalized_phone,
					NULLIF(LOWER(TRIM(COALESCE(email, ''))), '') AS normalized_email
				FROM contacts WHERE company_id = $1
			)
			SELECT n.id, COALESCE(n.name, ''), COALESCE(n.phone, ''), COALESCE(n.email, ''),
			       COALESCE(n.normalized_phone, ''), COALESCE(n.normalized_email, '')
			FROM normalized n
			WHERE EXISTS (
				SELECT 1 FROM normalized other
				WHERE other.id <> n.id AND (
					(n.normalized_phone IS NOT NULL AND other.normalized_phone = n.normalized_phone)
					OR (n.normalized_email IS NOT NULL AND other.normalized_email = n.normalized_email)
				)
			)
			ORDER BY COALESCE(n.normalized_phone, n.normalized_email), n.id
		`, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Erro ao detectar contatos duplicados"})
		}
		defer rows.Close()
		items := []fiber.Map{}
		for rows.Next() {
			var id, name, phone, email, normalizedPhone, normalizedEmail string
			if rows.Scan(&id, &name, &phone, &email, &normalizedPhone, &normalizedEmail) == nil {
				items = append(items, fiber.Map{
					"id": id, "name": name, "phone": phone, "email": email,
					"normalized_phone": normalizedPhone, "normalized_email": normalizedEmail,
				})
			}
		}
		return c.JSON(fiber.Map{"duplicates": items})
	}
}

func MergeContacts(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)
		primaryID := c.Params("id")
		var body struct {
			DuplicateID string `json:"duplicate_id"`
		}
		if c.BodyParser(&body) != nil || body.DuplicateID == "" || body.DuplicateID == primaryID {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Selecione dois contatos diferentes"})
		}
		tx, err := svc.DB.Begin()
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao iniciar mesclagem"})
		}
		defer tx.Rollback()

		var snapshotRaw []byte
		err = tx.QueryRow(`
			SELECT to_jsonb(c) FROM contacts c
			WHERE c.id = $1 AND c.company_id = $2
			FOR UPDATE
		`, body.DuplicateID, companyID).Scan(&snapshotRaw)
		if err != nil {
			return c.Status(404).JSON(fiber.Map{"error": "Contato duplicado não encontrado"})
		}
		var lockedPrimaryID string
		if tx.QueryRow(`SELECT id FROM contacts WHERE id = $1 AND company_id = $2 FOR UPDATE`,
			primaryID, companyID).Scan(&lockedPrimaryID) != nil {
			return c.Status(404).JSON(fiber.Map{"error": "Contato principal não encontrado"})
		}
		var snapshotFields map[string]interface{}
		_ = json.Unmarshal(snapshotRaw, &snapshotFields)
		sourcePhone, _ := snapshotFields["phone"].(string)
		_, _ = tx.Exec(`UPDATE contacts SET phone = NULL WHERE id = $1 AND company_id = $2`, body.DuplicateID, companyID)

		_, err = tx.Exec(`
			UPDATE contacts target SET
				name = COALESCE(NULLIF(target.name, ''), source.name),
				phone = COALESCE(NULLIF(target.phone, ''), NULLIF($4, '')),
				email = COALESCE(NULLIF(target.email, ''), source.email),
				avatar_url = COALESCE(target.avatar_url, source.avatar_url),
				notes = CONCAT_WS(E'\n', NULLIF(target.notes, ''), NULLIF(source.notes, '')),
				custom_fields = COALESCE(source.custom_fields, '{}'::jsonb) || COALESCE(target.custom_fields, '{}'::jsonb),
				customer_company_id = COALESCE(target.customer_company_id, source.customer_company_id),
				company_name = COALESCE(NULLIF(target.company_name, ''), source.company_name),
				position = COALESCE(NULLIF(target.position, ''), source.position),
				city = COALESCE(NULLIF(target.city, ''), source.city),
				state = COALESCE(NULLIF(target.state, ''), source.state),
				origin = COALESCE(NULLIF(target.origin, ''), source.origin),
				assigned_to = COALESCE(target.assigned_to, source.assigned_to),
				glpi_cnpj = CASE WHEN target.glpi_cnpj IS NULL THEN source.glpi_cnpj ELSE target.glpi_cnpj END,
				glpi_entity_id = CASE WHEN target.glpi_cnpj IS NULL THEN source.glpi_entity_id ELSE target.glpi_entity_id END,
				glpi_entity_name = CASE WHEN target.glpi_cnpj IS NULL THEN source.glpi_entity_name ELSE target.glpi_entity_name END,
				glpi_validated_at = CASE WHEN target.glpi_cnpj IS NULL THEN source.glpi_validated_at ELSE target.glpi_validated_at END,
				is_blocked = COALESCE(target.is_blocked, false) OR COALESCE(source.is_blocked, false),
				blocked_at = COALESCE(target.blocked_at, source.blocked_at),
				blocked_by = COALESCE(target.blocked_by, source.blocked_by),
				-- A refusal always survives: it is the same person.
				is_opted_out = choice.refused,
				opted_out_at = CASE WHEN choice.use_source THEN source.opted_out_at ELSE target.opted_out_at END,
				opt_out_reason = CASE WHEN choice.use_source THEN source.opt_out_reason ELSE target.opt_out_reason END,
				opt_out_source = CASE WHEN choice.use_source THEN source.opt_out_source ELSE target.opt_out_source END,
				consent_status = CASE WHEN choice.use_source THEN source.consent_status ELSE target.consent_status END,
				consent_source = CASE WHEN choice.use_source THEN source.consent_source ELSE target.consent_source END,
				consent_text = CASE WHEN choice.use_source THEN source.consent_text ELSE target.consent_text END,
				consent_given_at = CASE WHEN choice.use_source THEN source.consent_given_at ELSE target.consent_given_at END,
				consent_revoked_at = CASE WHEN choice.use_source THEN source.consent_revoked_at ELSE target.consent_revoked_at END,
				consent_updated_by = CASE WHEN choice.use_source THEN source.consent_updated_by ELSE target.consent_updated_by END,
				updated_at = NOW()
			FROM contacts source
			CROSS JOIN LATERAL (
				SELECT s.refused OR t.refused AS refused,
				       NOT t.refused AND (s.refused OR t.unknown) AS use_source
				FROM (SELECT COALESCE(source.is_opted_out, false) OR COALESCE(source.consent_status, '') IN ('revoked', 'opted_out') AS refused) s,
				     (SELECT COALESCE(is_opted_out, false) OR COALESCE(consent_status, '') IN ('revoked', 'opted_out') AS refused,
				             COALESCE(consent_status, 'unknown') = 'unknown' AS unknown
				      FROM contacts WHERE id = $1 AND company_id = $3) t
			) choice
			WHERE target.id = $1 AND source.id = $2
			  AND target.company_id = $3 AND source.company_id = $3
		`, primaryID, body.DuplicateID, companyID, sourcePhone)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao combinar os dados"})
		}
		mergeStatements := []struct {
			query string
			args  []interface{}
		}{
			{`INSERT INTO contact_tags(contact_id, tag_id)
			 SELECT $1, tag_id FROM contact_tags WHERE contact_id = $2 ON CONFLICT DO NOTHING`, []interface{}{primaryID, body.DuplicateID}},
			{`UPDATE conversations SET contact_id = $1 WHERE contact_id = $2 AND company_id = $3`, []interface{}{primaryID, body.DuplicateID, companyID}},
			{`UPDATE deals SET contact_id = $1 WHERE contact_id = $2 AND company_id = $3`, []interface{}{primaryID, body.DuplicateID, companyID}},
			{`UPDATE bot_executions SET contact_id = $1 WHERE contact_id = $2`, []interface{}{primaryID, body.DuplicateID}},
			{`DELETE FROM campaign_contacts duplicate USING campaign_contacts existing
			 WHERE duplicate.contact_id = $2 AND existing.contact_id = $1
			   AND duplicate.campaign_id = existing.campaign_id`, []interface{}{primaryID, body.DuplicateID}},
			{`UPDATE campaign_contacts SET contact_id = $1 WHERE contact_id = $2`, []interface{}{primaryID, body.DuplicateID}},
			{`UPDATE contact_consents SET contact_id = $1 WHERE contact_id = $2`, []interface{}{primaryID, body.DuplicateID}},
			{`UPDATE contact_channel_consents existing SET
				status = duplicate.status, source = duplicate.source, consent_text = duplicate.consent_text,
				proof = duplicate.proof, given_at = duplicate.given_at, revoked_at = duplicate.revoked_at,
				updated_by = duplicate.updated_by, updated_at = NOW()
			 FROM contact_channel_consents duplicate
			 WHERE duplicate.contact_id = $2 AND existing.contact_id = $1
			   AND duplicate.channel = existing.channel AND duplicate.purpose = existing.purpose
			   AND existing.status NOT IN ('revoked', 'denied', 'opted_out')
			   AND (duplicate.status IN ('revoked', 'denied', 'opted_out') OR existing.status = 'unknown')`, []interface{}{primaryID, body.DuplicateID}},
			{`DELETE FROM contact_channel_consents duplicate USING contact_channel_consents existing
			 WHERE duplicate.contact_id = $2 AND existing.contact_id = $1
			   AND duplicate.channel = existing.channel AND duplicate.purpose = existing.purpose`, []interface{}{primaryID, body.DuplicateID}},
			{`UPDATE contact_channel_consents SET contact_id = $1 WHERE contact_id = $2`, []interface{}{primaryID, body.DuplicateID}},
			{`UPDATE campaign_delivery_events SET contact_id = $1 WHERE contact_id = $2`, []interface{}{primaryID, body.DuplicateID}},
			{`UPDATE data_subject_requests SET contact_id = $1 WHERE contact_id = $2`, []interface{}{primaryID, body.DuplicateID}},
		}
		for _, statement := range mergeStatements {
			if _, err := tx.Exec(statement.query, statement.args...); err != nil {
				return c.Status(500).JSON(fiber.Map{"error": "Erro ao transferir o histórico do contato"})
			}
		}
		if err := joinOpenConversations(tx, companyID, primaryID); err != nil {
			log.Printf("[CONTACTS] failed to join the open conversations of %s: %v", primaryID, err)
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao unir as conversas abertas"})
		}
		// The duplicate may itself have absorbed others; that record follows
		// the surviving contact, otherwise it blocks the deletion below.
		if _, err := tx.Exec(`UPDATE contact_merge_history SET primary_contact_id = $1 WHERE primary_contact_id = $2 AND company_id = $3`,
			primaryID, body.DuplicateID, companyID); err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao transferir o histórico do contato"})
		}
		snapshot := json.RawMessage(snapshotRaw)
		_, err = tx.Exec(`
			INSERT INTO contact_merge_history
				(id, company_id, primary_contact_id, merged_contact_id, merged_snapshot, merged_by)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, uuid.New().String(), companyID, primaryID, body.DuplicateID, snapshot, userID)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao registrar histórico da mesclagem"})
		}
		if _, err = tx.Exec(`DELETE FROM contacts WHERE id = $1 AND company_id = $2`, body.DuplicateID, companyID); err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao finalizar mesclagem"})
		}
		if err = tx.Commit(); err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao confirmar mesclagem"})
		}
		logAuditEvent(svc.DB, c, "contact.merge", "contact", primaryID, fiber.Map{"merged_contact_id": body.DuplicateID})
		return c.JSON(fiber.Map{"message": "Contatos mesclados", "contact_id": primaryID})
	}
}

// joinOpenConversations leaves one open conversation per channel, the most
// recent. Both contacts may have been in service, and a person's next message
// lands in only one of them. The others are closed without resolved_at, so they
// do not count as finished attendances.
func joinOpenConversations(tx *sql.Tx, companyID, contactID string) error {
	rows, err := tx.Query(`
		SELECT c.id::text, FIRST_VALUE(c.id::text) OVER (
			PARTITION BY c.channel_id ORDER BY COALESCE(c.last_message_at, c.created_at) DESC, c.id)
		FROM conversations c LEFT JOIN channels ch ON ch.id = c.channel_id
		WHERE c.company_id = $1 AND c.contact_id = $2 AND COALESCE(c.status, 'open') <> 'resolved' AND COALESCE(ch.type, '') <> 'email'
		ORDER BY COALESCE(c.last_message_at, c.created_at) DESC
	`, companyID, contactID)
	if err != nil {
		return err
	}
	extra := [][2]string{}
	for rows.Next() {
		var id, kept string
		if err := rows.Scan(&id, &kept); err != nil {
			rows.Close()
			return err
		}
		if id != kept {
			extra = append(extra, [2]string{id, kept})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, pair := range extra {
		if _, err := tx.Exec(`
			UPDATE conversations kept SET
				assigned_to = COALESCE(kept.assigned_to, other.assigned_to), team_id = COALESCE(kept.team_id, other.team_id),
				status = CASE WHEN kept.status = 'open' AND kept.assigned_to IS NULL AND other.assigned_to IS NOT NULL THEN 'in_progress' ELSE kept.status END,
				unread_count = COALESCE(kept.unread_count, 0) + COALESCE(other.unread_count, 0), updated_at = NOW()
			FROM conversations other WHERE other.id = $1 AND kept.id = $2
		`, pair[0], pair[1]); err != nil {
			return err
		}
		for _, query := range []string{
			`UPDATE conversations SET status = 'resolved', unread_count = 0, updated_at = NOW() WHERE id = $1`,
			`DELETE FROM glpi_flow_states WHERE conversation_id = $1`,
			`UPDATE bot_executions SET status = 'cancelled', completed_at = NOW() WHERE conversation_id = $1 AND status IN ('waiting', 'external_wait')`,
		} {
			if _, err := tx.Exec(query, pair[0]); err != nil {
				return err
			}
		}
	}
	return nil
}

func GetContacts(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		search := c.Query("search")
		limit, offset := pageLimits(c)
		blocked := c.QueryBool("blocked", false)

		contacts, total, err := svc.Contact.GetContacts(companyID, search, limit, offset, blocked)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{
			"contacts": contacts,
			"total":    total,
			"limit":    limit,
			"offset":   offset,
		})
	}
}

func BlockContact(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)
		contactID := c.Params("id")
		result, err := svc.DB.Exec(`
			UPDATE contacts SET is_blocked = true, blocked_at = NOW(), blocked_by = $1, updated_at = NOW()
			WHERE id = $2 AND company_id = $3
		`, userID, contactID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Erro ao bloquear contato"})
		}
		rows, _ := result.RowsAffected()
		if rows == 0 {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Contato não encontrado"})
		}
		logAuditEvent(svc.DB, c, "contact.block", "contact", contactID, nil)
		return c.JSON(fiber.Map{"message": "Contato bloqueado"})
	}
}

func UnblockContact(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		contactID := c.Params("id")
		result, err := svc.DB.Exec(`
			UPDATE contacts SET is_blocked = false, blocked_at = NULL, blocked_by = NULL, updated_at = NOW()
			WHERE id = $1 AND company_id = $2
		`, contactID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Erro ao desbloquear contato"})
		}
		rows, _ := result.RowsAffected()
		if rows == 0 {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Contato não encontrado"})
		}
		logAuditEvent(svc.DB, c, "contact.unblock", "contact", contactID, nil)
		return c.JSON(fiber.Map{"message": "Contato desbloqueado"})
	}
}

// UnlinkContactGLPI clears the GLPI CNPJ remembered for a contact so the bot
// flow asks for and re-validates the CNPJ on the next conversation.
func UnlinkContactGLPI(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		contactID := c.Params("id")

		// Capture the previous CNPJ (for the audit trail) while clearing it.
		// A CTE reads the old value before the UPDATE runs.
		var previousCNPJ sql.NullString
		err := svc.DB.QueryRow(`
			WITH previous AS (
				SELECT glpi_cnpj FROM contacts WHERE id = $1 AND company_id = $2
			), updated AS (
				UPDATE contacts
				SET glpi_cnpj = NULL, glpi_entity_id = NULL, glpi_entity_name = NULL,
				    glpi_validated_at = NULL, updated_at = NOW()
				WHERE id = $1 AND company_id = $2
				RETURNING id
			)
			SELECT previous.glpi_cnpj FROM previous
			WHERE EXISTS (SELECT 1 FROM updated)
		`, contactID, companyID).Scan(&previousCNPJ)
		if err == sql.ErrNoRows {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Contato não encontrado"})
		}
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Erro ao desvincular CNPJ"})
		}
		var meta interface{}
		if previousCNPJ.Valid && previousCNPJ.String != "" {
			meta = fiber.Map{"glpi_cnpj": previousCNPJ.String}
		}
		logAuditEvent(svc.DB, c, "contact.glpi.unlink", "contact", contactID, meta)
		return c.JSON(fiber.Map{"message": "CNPJ desvinculado"})
	}
}

func GetContact(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		contactID := c.Params("id")

		contact, err := svc.Contact.GetContactByID(contactID, companyID)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Contact not found"})
		}

		return c.JSON(contact)
	}
}

func CreateContact(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		var req services.CreateContactRequest
		if err := c.BodyParser(&req); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request body"})
		}

		contact, err := svc.Contact.CreateContact(companyID, &req)
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}
		logAuditEvent(svc.DB, c, "contact.create", "contact", contact.ID, fiber.Map{"name": contact.Name, "email": contact.Email, "phone": contact.Phone})
		if req.ConsentStatus != nil && *req.ConsentStatus != "" && *req.ConsentStatus != "unknown" {
			recordContactConsent(svc.DB, companyID, contact.ID, c.Locals("user_id").(string), *req.ConsentStatus, stringPtrValue(req.ConsentSource), "", stringPtrValue(req.ConsentText), c.IP(), c.Get("User-Agent"))
		}

		return c.Status(fiber.StatusCreated).JSON(contact)
	}
}

func UpdateContact(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		contactID := c.Params("id")

		var req services.UpdateContactRequest
		if err := c.BodyParser(&req); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request body"})
		}

		// The form always sends the consent fields; only a change is history.
		var oldStatus, oldSource, oldText string
		_ = svc.DB.QueryRow(`SELECT COALESCE(consent_status, 'unknown'), COALESCE(consent_source, ''), COALESCE(consent_text, '')
			FROM contacts WHERE id = $1 AND company_id = $2`, contactID, companyID).Scan(&oldStatus, &oldSource, &oldText)

		contact, err := svc.Contact.UpdateContact(contactID, companyID, &req)
		if errors.Is(err, services.ErrContactPhoneInUse) {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": err.Error()})
		}
		if errors.Is(err, services.ErrInvalidPhone) || errors.Is(err, services.ErrInvalidContactLink) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}
		if errors.Is(err, sql.ErrNoRows) {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Contato não encontrado"})
		}
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		if req.TagIDs != nil {
			uniqueTagIDs := make([]string, 0, len(*req.TagIDs))
			seen := make(map[string]struct{}, len(*req.TagIDs))
			for _, tagID := range *req.TagIDs {
				if _, err := uuid.Parse(tagID); err != nil {
					return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Tag inválida"})
				}
				if _, exists := seen[tagID]; !exists {
					seen[tagID] = struct{}{}
					uniqueTagIDs = append(uniqueTagIDs, tagID)
				}
			}
			previous := map[string]bool{}
			for _, tag := range contact.Tags {
				previous[tag.ID] = true
			}
			if err := svc.Contact.ReplaceContactTags(contactID, companyID, uniqueTagIDs); err != nil {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
			}
			safe.Go("bot-tag-added", func() {
				for _, tagID := range uniqueTagIDs {
					if !previous[tagID] {
						svc.Bot.TriggerTagAdded(companyID, contactID, tagID)
					}
				}
			})
			contact, err = svc.Contact.GetContactByID(contactID, companyID)
			if err != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
			}
		}
		logAuditEvent(svc.DB, c, "contact.update", "contact", contactID, fiber.Map{"name": contact.Name, "email": contact.Email, "phone": contact.Phone})
		if req.ConsentStatus != nil && *req.ConsentStatus != "" && (*req.ConsentStatus != oldStatus ||
			(req.ConsentSource != nil && *req.ConsentSource != oldSource) || (req.ConsentText != nil && *req.ConsentText != oldText)) {
			recordContactConsent(svc.DB, companyID, contactID, c.Locals("user_id").(string), *req.ConsentStatus, stringPtrValue(req.ConsentSource), stringPtrValue(req.OptOutReason), stringPtrValue(req.ConsentText), c.IP(), c.Get("User-Agent"))
		}

		return c.JSON(contact)
	}
}

func DeleteContact(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		contactID := c.Params("id")

		if err := svc.Contact.DeleteContact(contactID, companyID); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		logAuditEvent(svc.DB, c, "contact.delete", "contact", contactID, nil)

		return c.JSON(fiber.Map{"message": "Contact deleted"})
	}
}

// BulkDeleteContacts removes the selected contacts from the authenticated
// tenant. A small cap keeps an accidental or scripted request from becoming
// an unbounded destructive operation.
func BulkDeleteContacts(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var body struct {
			ContactIDs []string `json:"contact_ids"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Dados inválidos"})
		}
		if len(body.ContactIDs) == 0 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Selecione ao menos um contato"})
		}
		if len(body.ContactIDs) > 500 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Selecione no máximo 500 contatos por vez"})
		}

		uniqueIDs := make([]string, 0, len(body.ContactIDs))
		seen := make(map[string]struct{}, len(body.ContactIDs))
		for _, contactID := range body.ContactIDs {
			if _, err := uuid.Parse(contactID); err != nil {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Contato inválido"})
			}
			if _, exists := seen[contactID]; !exists {
				seen[contactID] = struct{}{}
				uniqueIDs = append(uniqueIDs, contactID)
			}
		}

		deleted, err := svc.Contact.DeleteContacts(uniqueIDs, c.Locals("company_id").(string))
		if err != nil {
			log.Printf("[CONTACTS] bulk delete failed for company %s (%d contacts): %v", c.Locals("company_id"), len(uniqueIDs), err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Erro ao remover contatos"})
		}
		logAuditEvent(svc.DB, c, "contact.bulk_delete", "contact", "", fiber.Map{"requested": len(uniqueIDs), "deleted": deleted})
		return c.JSON(fiber.Map{"deleted": deleted})
	}
}

func UpdateContactConsent(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)
		contactID := c.Params("id")

		var body struct {
			Status      string `json:"status"`
			Source      string `json:"source"`
			Reason      string `json:"reason"`
			ConsentText string `json:"consent_text"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		if body.Status != "granted" && body.Status != "revoked" && body.Status != "opted_out" && body.Status != "unknown" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Status de consentimento inválido"})
		}

		contact, err := updateContactConsentState(svc.DB, companyID, contactID, userID, body.Status, body.Source, body.Reason, body.ConsentText)
		if errors.Is(err, sql.ErrNoRows) {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Contato não encontrado"})
		}
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		recordContactConsent(svc.DB, companyID, contactID, userID, body.Status, body.Source, body.Reason, body.ConsentText, c.IP(), c.Get("User-Agent"))
		logAuditEvent(svc.DB, c, "contact.consent.update", "contact", contactID, fiber.Map{"status": body.Status, "source": body.Source, "reason": body.Reason})

		return c.JSON(contact)
	}
}

func GetContactAudit(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		contactID := c.Params("id")

		consents, err := listContactConsents(svc.DB, companyID, contactID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		audit, err := listContactAuditLogs(svc.DB, companyID, contactID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"consents": consents, "audit": audit})
	}
}

func ExportContactData(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		contactID := c.Params("id")

		contact, err := svc.Contact.GetContactByID(contactID, companyID)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Contact not found"})
		}
		consents, err := listContactConsents(svc.DB, companyID, contactID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		audit, err := listContactAuditLogs(svc.DB, companyID, contactID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		conversations, err := listContactConversationExport(svc.DB, companyID, contactID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		messages, err := listContactMessagesExport(svc.DB, companyID, contactID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		logAuditEvent(svc.DB, c, "contact.export", "contact", contactID, nil)
		c.Set("Content-Disposition", fmt.Sprintf("attachment; filename=contato-%s-lgpd.json", contactID))
		return c.JSON(fiber.Map{
			"exported_at":     time.Now(),
			"contact":         contact,
			"consents":        consents,
			"audit":           audit,
			"conversations":   conversations,
			"messages":        messages,
			"legal_notice":    "Exportação de dados pessoais solicitada no CRM.",
			"data_subject_id": contactID,
		})
	}
}

func AddContactTag(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		contactID := c.Params("id")

		var body struct {
			TagID string `json:"tag_id"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		if _, err := uuid.Parse(body.TagID); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Tag inválida"})
		}
		if err := svc.Contact.AddTagToContact(contactID, body.TagID, companyID); errors.Is(err, services.ErrContactOrTagNotFound) {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Contato ou etiqueta não encontrados"})
		} else if err != nil {
			log.Printf("[CONTACTS] failed to tag contact %s: %v", contactID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível adicionar a etiqueta"})
		}

		safe.Go("bot-tag-added", func() { svc.Bot.TriggerTagAdded(companyID, contactID, body.TagID) })

		return c.JSON(fiber.Map{"message": "Tag added"})
	}
}

func RemoveContactTag(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		contactID := c.Params("id")
		tagID := c.Params("tagId")

		if err := svc.Contact.RemoveTagFromContact(contactID, tagID, companyID); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"message": "Tag removed"})
	}
}

func updateContactConsentState(db *sql.DB, companyID, contactID, userID, status, source, reason, consentText string) (fiber.Map, error) {
	shouldOptOut := status == "opted_out" || status == "revoked"
	_, err := db.Exec(`
		UPDATE contacts
		SET consent_status = $1::text,
			consent_source = NULLIF($2, ''),
			consent_text = NULLIF($3, ''),
			consent_given_at = CASE WHEN $1::text = 'granted' THEN COALESCE(consent_given_at, NOW()) ELSE consent_given_at END,
			consent_revoked_at = CASE WHEN $1::text IN ('revoked', 'opted_out') THEN NOW() WHEN $1::text = 'granted' THEN NULL ELSE consent_revoked_at END,
			consent_updated_by = NULLIF($4, '')::uuid,
			is_opted_out = $5,
			opted_out_at = CASE WHEN $5 THEN NOW() ELSE NULL END,
			opt_out_reason = CASE WHEN $5 THEN NULLIF($6, '') ELSE NULL END,
			opt_out_source = CASE WHEN $5 THEN NULLIF($2, '') ELSE NULL END,
			updated_at = NOW()
		WHERE id = $7 AND company_id = $8
	`, status, source, consentText, userID, shouldOptOut, reason, contactID, companyID)
	if err != nil {
		return nil, err
	}

	var id, consentStatus string
	var isOptedOut bool
	var consentGivenAt, consentRevokedAt, optedOutAt sql.NullTime
	var optOutReason, optOutSource sql.NullString
	err = db.QueryRow(`
		SELECT id, COALESCE(consent_status, 'unknown'), COALESCE(is_opted_out, false),
		       consent_given_at, consent_revoked_at, opted_out_at, opt_out_reason, opt_out_source
		FROM contacts WHERE id = $1 AND company_id = $2
	`, contactID, companyID).Scan(&id, &consentStatus, &isOptedOut, &consentGivenAt, &consentRevokedAt, &optedOutAt, &optOutReason, &optOutSource)
	if err != nil {
		return nil, err
	}
	return fiber.Map{
		"id":                 id,
		"consent_status":     consentStatus,
		"is_opted_out":       isOptedOut,
		"consent_given_at":   nullableTimeMapValue(consentGivenAt),
		"consent_revoked_at": nullableTimeMapValue(consentRevokedAt),
		"opted_out_at":       nullableTimeMapValue(optedOutAt),
		"opt_out_reason":     nullableStringMapValue(optOutReason),
		"opt_out_source":     nullableStringMapValue(optOutSource),
	}, nil
}

func recordContactConsent(db *sql.DB, companyID, contactID, userID, status, source, reason, consentText, ipAddress, userAgent string) {
	_, _ = db.Exec(`
		INSERT INTO contact_consents (id, company_id, contact_id, user_id, status, source, reason, consent_text, ip_address, user_agent)
		VALUES ($1, $2, $3, NULLIF($4, '')::uuid, $5, NULLIF($6, ''), NULLIF($7, ''), NULLIF($8, ''), $9, $10)
	`, uuid.New().String(), companyID, contactID, userID, status, source, reason, consentText, ipAddress, userAgent)
}

func listContactConsents(db *sql.DB, companyID, contactID string) ([]fiber.Map, error) {
	rows, err := db.Query(`
		SELECT cc.id, cc.status, COALESCE(cc.source, ''), COALESCE(cc.reason, ''), COALESCE(cc.consent_text, ''),
		       COALESCE(u.name, 'Sistema'), cc.created_at
		FROM contact_consents cc
		LEFT JOIN users u ON u.id = cc.user_id
		WHERE cc.company_id = $1 AND cc.contact_id = $2
		ORDER BY cc.created_at DESC
	`, companyID, contactID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []fiber.Map{}
	for rows.Next() {
		var id, status, source, reason, consentText, userName string
		var createdAt time.Time
		if err := rows.Scan(&id, &status, &source, &reason, &consentText, &userName, &createdAt); err != nil {
			return nil, err
		}
		items = append(items, fiber.Map{"id": id, "status": status, "source": source, "reason": reason, "consent_text": consentText, "user_name": userName, "created_at": createdAt})
	}
	return items, rows.Err()
}

func listContactAuditLogs(db *sql.DB, companyID, contactID string) ([]fiber.Map, error) {
	rows, err := db.Query(`
		SELECT al.id, al.action, COALESCE(u.name, 'Sistema'), COALESCE(al.ip_address, ''), COALESCE(al.metadata, '{}'::jsonb), al.created_at
		FROM audit_logs al
		LEFT JOIN users u ON u.id = al.user_id
		WHERE al.company_id = $1 AND al.entity_type = 'contact' AND al.entity_id = $2
		ORDER BY al.created_at DESC
		LIMIT 100
	`, companyID, contactID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []fiber.Map{}
	for rows.Next() {
		var id, action, userName, ipAddress string
		var metadata []byte
		var createdAt time.Time
		if err := rows.Scan(&id, &action, &userName, &ipAddress, &metadata, &createdAt); err != nil {
			return nil, err
		}
		items = append(items, fiber.Map{"id": id, "action": action, "user_name": userName, "ip_address": ipAddress, "metadata": string(metadata), "created_at": createdAt})
	}
	return items, rows.Err()
}

func listContactConversationExport(db *sql.DB, companyID, contactID string) ([]fiber.Map, error) {
	rows, err := db.Query(`
		SELECT conv.id, COALESCE(conv.subject, ''), COALESCE(ch.name, ''), COALESCE(ch.type, ''),
		       COALESCE(conv.status, ''), conv.created_at, COALESCE(conv.last_message_at, conv.created_at)
		FROM conversations conv
		LEFT JOIN channels ch ON ch.id = conv.channel_id
		WHERE conv.company_id = $1 AND conv.contact_id = $2
		ORDER BY COALESCE(conv.last_message_at, conv.created_at) DESC
	`, companyID, contactID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []fiber.Map{}
	for rows.Next() {
		var id, subject, channelName, channelType, status string
		var createdAt, lastMessageAt time.Time
		if err := rows.Scan(&id, &subject, &channelName, &channelType, &status, &createdAt, &lastMessageAt); err != nil {
			return nil, err
		}
		items = append(items, fiber.Map{"id": id, "subject": subject, "channel_name": channelName, "channel_type": channelType, "status": status, "created_at": createdAt, "last_message_at": lastMessageAt})
	}
	return items, rows.Err()
}

func listContactMessagesExport(db *sql.DB, companyID, contactID string) ([]fiber.Map, error) {
	rows, err := db.Query(`
		SELECT m.id, m.conversation_id, COALESCE(m.sender_type, ''), COALESCE(m.content, ''),
		       COALESCE(m.message_type, ''), COALESCE(m.media_url, ''), COALESCE(m.status, ''), m.created_at
		FROM messages m
		JOIN conversations conv ON conv.id = m.conversation_id
		WHERE m.company_id = $1 AND conv.company_id = $1 AND conv.contact_id = $2
		ORDER BY m.created_at ASC
	`, companyID, contactID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []fiber.Map{}
	for rows.Next() {
		var id, conversationID, senderType, content, messageType, mediaURL, status string
		var createdAt time.Time
		if err := rows.Scan(&id, &conversationID, &senderType, &content, &messageType, &mediaURL, &status, &createdAt); err != nil {
			return nil, err
		}
		items = append(items, fiber.Map{"id": id, "conversation_id": conversationID, "sender_type": senderType, "content": content, "message_type": messageType, "media_url": mediaURL, "status": status, "created_at": createdAt})
	}
	return items, rows.Err()
}

func stringPtrValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func nullableTimeMapValue(value sql.NullTime) interface{} {
	if !value.Valid {
		return nil
	}
	return value.Time
}

func nullableStringMapValue(value sql.NullString) interface{} {
	if !value.Valid {
		return nil
	}
	return value.String
}
