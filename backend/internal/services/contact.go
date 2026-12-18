package services

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/evocrm/backend/internal/models"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

type ContactService struct {
	db *sql.DB
}

func NewContactService(db *sql.DB) *ContactService {
	return &ContactService{db: db}
}

type CreateContactRequest struct {
	Name              *string `json:"name"`
	Phone             *string `json:"phone"`
	Email             *string `json:"email"`
	CustomerCompanyID *string `json:"customer_company_id"`
	CompanyName       *string `json:"company_name"`
	Position          *string `json:"position"`
	City              *string `json:"city"`
	State             *string `json:"state"`
	Origin            *string `json:"origin"`
	Notes             *string `json:"notes"`
	ConsentStatus     *string `json:"consent_status"`
	ConsentSource     *string `json:"consent_source"`
	ConsentText       *string `json:"consent_text"`
}

type UpdateContactRequest struct {
	Name              *string   `json:"name"`
	Phone             *string   `json:"phone"`
	Email             *string   `json:"email"`
	CustomerCompanyID *string   `json:"customer_company_id"`
	CompanyName       *string   `json:"company_name"`
	Position          *string   `json:"position"`
	City              *string   `json:"city"`
	State             *string   `json:"state"`
	Origin            *string   `json:"origin"`
	Notes             *string   `json:"notes"`
	AssignedTo        *string   `json:"assigned_to"`
	IsOptedOut        *bool     `json:"is_opted_out"`
	OptOutReason      *string   `json:"opt_out_reason"`
	OptOutSource      *string   `json:"opt_out_source"`
	ConsentStatus     *string   `json:"consent_status"`
	ConsentSource     *string   `json:"consent_source"`
	ConsentText       *string   `json:"consent_text"`
	TagIDs            *[]string `json:"tag_ids"`
}

// GetContacts returns contacts for a company
func (s *ContactService) GetContacts(companyID string, search string, limit, offset int, blocked bool) ([]models.Contact, int, error) {
	if limit == 0 {
		limit = 50
	}

	// Count query
	countQuery := `
		SELECT COUNT(*)
		FROM contacts c
		LEFT JOIN customer_companies cc ON c.customer_company_id = cc.id
		WHERE c.company_id = $1 AND c.is_blocked = $2
	`
	args := []interface{}{companyID, blocked}
	argIdx := 3

	if search != "" {
		countQuery += fmt.Sprintf(" AND (c.name ILIKE $%[1]d OR c.phone ILIKE $%[1]d OR c.email ILIKE $%[1]d OR c.company_name ILIKE $%[1]d OR cc.name ILIKE $%[1]d OR c.phone LIKE ANY($%[2]d))", argIdx, argIdx+1)
		args = append(args, "%"+EscapeLike(search)+"%", pq.Array(PhoneSearchPatterns(search)))
		argIdx += 2
	}

	var total int
	s.db.QueryRow(countQuery, args...).Scan(&total)

	// Data query
	query := `
		SELECT c.id, c.company_id, c.name, c.phone, c.email, c.customer_company_id, cc.name,
			   c.company_name, c.position, c.city, c.state, c.origin, c.avatar_url, c.notes,
			   c.assigned_to, c.is_opted_out, c.is_blocked, c.blocked_at, c.blocked_by, c.opted_out_at, c.opt_out_reason, c.opt_out_source,
			   c.consent_status, c.consent_source, c.consent_text, c.consent_given_at, c.consent_revoked_at,
			   c.created_at, c.updated_at
		FROM contacts c
		LEFT JOIN customer_companies cc ON c.customer_company_id = cc.id
		WHERE c.company_id = $1 AND c.is_blocked = $2
	`
	dataArgs := []interface{}{companyID, blocked}
	dataArgIdx := 3

	if search != "" {
		query += fmt.Sprintf(" AND (c.name ILIKE $%[1]d OR c.phone ILIKE $%[1]d OR c.email ILIKE $%[1]d OR c.company_name ILIKE $%[1]d OR cc.name ILIKE $%[1]d OR c.phone LIKE ANY($%[2]d))", dataArgIdx, dataArgIdx+1)
		dataArgs = append(dataArgs, "%"+EscapeLike(search)+"%", pq.Array(PhoneSearchPatterns(search)))
		dataArgIdx += 2
	}

	query += " ORDER BY LOWER(COALESCE(NULLIF(c.name, ''), NULLIF(c.phone, ''), NULLIF(c.email, ''), '')), c.created_at DESC, c.id"
	query += fmt.Sprintf(" LIMIT $%d OFFSET $%d", dataArgIdx, dataArgIdx+1)
	dataArgs = append(dataArgs, limit, offset)

	rows, err := s.db.Query(query, dataArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to fetch contacts: %w", err)
	}
	defer rows.Close()

	var contacts []models.Contact
	for rows.Next() {
		var c models.Contact
		err := rows.Scan(
			&c.ID, &c.CompanyID, &c.Name, &c.Phone, &c.Email, &c.CustomerCompanyID, &c.CustomerCompanyName, &c.CompanyName,
			&c.Position, &c.City, &c.State, &c.Origin, &c.AvatarURL, &c.Notes,
			&c.AssignedTo, &c.IsOptedOut, &c.IsBlocked, &c.BlockedAt, &c.BlockedBy, &c.OptedOutAt, &c.OptOutReason, &c.OptOutSource,
			&c.ConsentStatus, &c.ConsentSource, &c.ConsentText, &c.ConsentGivenAt, &c.ConsentRevokedAt,
			&c.CreatedAt, &c.UpdatedAt,
		)
		if err != nil {
			continue
		}
		contacts = append(contacts, c)
	}

	return contacts, total, nil
}

// GetContactByID returns a single contact
func (s *ContactService) GetContactByID(contactID, companyID string) (*models.Contact, error) {
	var c models.Contact
	err := s.db.QueryRow(`
		SELECT c.id, c.company_id, c.name, c.phone, c.email, c.customer_company_id, cc.name,
			   c.company_name, c.position, c.city, c.state, c.origin,
			   c.avatar_url, c.notes, c.assigned_to, c.is_opted_out, c.is_blocked, c.blocked_at, c.blocked_by, c.opted_out_at, c.opt_out_reason, c.opt_out_source,
			   c.consent_status, c.consent_source, c.consent_text, c.consent_given_at, c.consent_revoked_at,
			   c.created_at, c.updated_at
		FROM contacts c
		LEFT JOIN customer_companies cc ON c.customer_company_id = cc.id
		WHERE c.id = $1 AND c.company_id = $2
	`, contactID, companyID).Scan(
		&c.ID, &c.CompanyID, &c.Name, &c.Phone, &c.Email, &c.CustomerCompanyID, &c.CustomerCompanyName, &c.CompanyName,
		&c.Position, &c.City, &c.State, &c.Origin, &c.AvatarURL, &c.Notes,
		&c.AssignedTo, &c.IsOptedOut, &c.IsBlocked, &c.BlockedAt, &c.BlockedBy, &c.OptedOutAt, &c.OptOutReason, &c.OptOutSource,
		&c.ConsentStatus, &c.ConsentSource, &c.ConsentText, &c.ConsentGivenAt, &c.ConsentRevokedAt,
		&c.CreatedAt, &c.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("contact not found: %w", err)
	}

	// Get tags
	tagRows, err := s.db.Query(`
		SELECT t.id, t.company_id, t.name, t.color
		FROM tags t
		INNER JOIN contact_tags ct ON t.id = ct.tag_id
		WHERE ct.contact_id = $1
	`, contactID)
	if err == nil {
		defer tagRows.Close()
		for tagRows.Next() {
			var tag models.Tag
			tagRows.Scan(&tag.ID, &tag.CompanyID, &tag.Name, &tag.Color)
			c.Tags = append(c.Tags, tag)
		}
	}

	return &c, nil
}

// CreateContact creates a new contact
func (s *ContactService) CreateContact(companyID string, req *CreateContactRequest) (*models.Contact, error) {
	// Normalize the same way incoming WhatsApp webhooks resolve a contact's
	// phone (NormalizeEvolutionPhone) — otherwise a contact typed in here
	// with a differently formatted number (missing "55", missing the "nono
	// dígito", etc.) than their actual WhatsApp JID becomes a second, split
	// contact the moment they message in, with their own separate
	// conversation history.
	if req.Phone != nil {
		normalized := NormalizeEvolutionPhone(*req.Phone)
		if strings.TrimSpace(normalized) == "" {
			// An empty string is a real value to PostgreSQL (and therefore to
			// the partial unique phone index). Leaving it here meant only one
			// contact without a phone could be created per company.
			req.Phone = nil
		} else if !ValidPhone(normalized) {
			return nil, ErrInvalidPhone
		} else {
			req.Phone = &normalized
		}
	}
	if err := s.checkCustomerCompany(companyID, req.CustomerCompanyID); err != nil {
		return nil, err
	}
	if req.Email != nil {
		email := strings.TrimSpace(*req.Email)
		if email == "" {
			req.Email = nil
		} else {
			req.Email = &email
		}
	}
	// Check for duplicate phone, including the other "nono dígito" form so
	// this doesn't become the door that creates the second, split contact.
	if req.Phone != nil && *req.Phone != "" {
		if _, exists := FindContactIDByPhone(s.db, companyID, *req.Phone); exists {
			return nil, ErrContactPhoneInUse
		}
	}

	id := uuid.New().String()
	_, err := s.db.Exec(`
		INSERT INTO contacts (id, company_id, name, phone, email, customer_company_id, company_name, position, city, state, origin, notes,
			consent_status, consent_source, consent_text, consent_given_at, consent_revoked_at, is_opted_out, opted_out_at)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, '')::uuid, $7, $8, $9, $10, $11, $12,
			COALESCE(NULLIF($13, ''), 'unknown'), NULLIF($14, ''), NULLIF($15, ''),
			CASE WHEN NULLIF($13, '') = 'granted' THEN NOW() ELSE NULL END,
			CASE WHEN NULLIF($13, '') IN ('revoked', 'opted_out') THEN NOW() ELSE NULL END,
			CASE WHEN NULLIF($13, '') IN ('revoked', 'opted_out') THEN true ELSE false END,
			CASE WHEN NULLIF($13, '') IN ('revoked', 'opted_out') THEN NOW() ELSE NULL END)
	`, id, companyID, req.Name, req.Phone, req.Email, stringPtrValue(req.CustomerCompanyID), req.CompanyName, req.Position, req.City, req.State, req.Origin, req.Notes,
		stringPtrValue(req.ConsentStatus), stringPtrValue(req.ConsentSource), stringPtrValue(req.ConsentText))
	if err != nil {
		var dbErr *pq.Error
		if errors.As(err, &dbErr) && dbErr.Code == "23505" {
			return nil, ErrContactPhoneInUse
		}
		return nil, fmt.Errorf("failed to create contact: %w", err)
	}

	return s.GetContactByID(id, companyID)
}

// ErrContactPhoneInUse is returned when the phone belongs to another contact.
var ErrContactPhoneInUse = errors.New("Já existe outro contato com este telefone")

// ErrInvalidContactLink is returned when the company or the attendant informed
// does not belong to the tenant.
var ErrInvalidContactLink = errors.New("Empresa ou responsável inválido")

func (s *ContactService) checkCustomerCompany(companyID string, customerCompanyID *string) error {
	if customerCompanyID == nil || *customerCompanyID == "" {
		return nil
	}
	var owned bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM customer_companies WHERE id::text = $1 AND company_id = $2)`, *customerCompanyID, companyID).Scan(&owned); err != nil {
		return err
	}
	if !owned {
		return ErrInvalidContactLink
	}
	return nil
}

// UpdateContact updates an existing contact
func (s *ContactService) UpdateContact(contactID, companyID string, req *UpdateContactRequest) (*models.Contact, error) {
	if req.Phone != nil {
		normalized := strings.TrimSpace(NormalizeEvolutionPhone(*req.Phone))
		req.Phone = &normalized
	}
	if err := s.checkCustomerCompany(companyID, req.CustomerCompanyID); err != nil {
		return nil, err
	}
	if req.AssignedTo != nil {
		if *req.AssignedTo == "" {
			req.AssignedTo = nil
		} else {
			var owned bool
			if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE id::text = $1 AND company_id = $2)`, *req.AssignedTo, companyID).Scan(&owned); err != nil {
				return nil, err
			} else if !owned {
				return nil, ErrInvalidContactLink
			}
		}
	}
	var currentPhone, currentCompany string
	if err := s.db.QueryRow(`SELECT COALESCE(phone, ''), COALESCE(customer_company_id::text, '') FROM contacts WHERE id = $1 AND company_id = $2`, contactID, companyID).Scan(&currentPhone, &currentCompany); err != nil {
		return nil, fmt.Errorf("contact not found: %w", err)
	}
	// Only a changed number is checked, so an old record can still be edited.
	if req.Phone != nil && *req.Phone != "" && *req.Phone != currentPhone {
		if !ValidPhone(*req.Phone) {
			return nil, ErrInvalidPhone
		}
		// The unique index compares the exact digits and would let the same
		// number in again with or without the "nono dígito".
		var taken bool
		if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM contacts WHERE company_id = $1 AND id <> $2 AND phone IN ($3, $4))`,
			companyID, contactID, *req.Phone, BrazilianPhoneNinthDigitVariant(*req.Phone)).Scan(&taken); err != nil {
			return nil, err
		} else if taken {
			return nil, ErrContactPhoneInUse
		}
	}
	_, err := s.db.Exec(`
		UPDATE contacts SET
			name = COALESCE($3, name),
			-- '' clears the phone; stored as NULL because the unique index treats
			-- '' as a number and allowed a single contact without phone.
			phone = CASE WHEN $4::text IS NULL THEN phone ELSE NULLIF($4::text, '') END,
			email = COALESCE($5, email),
			-- '' unlinks the company; an omitted field keeps it.
			customer_company_id = CASE WHEN $6::text IS NULL THEN customer_company_id ELSE NULLIF($6::text, '')::uuid END,
			company_name = COALESCE($7, company_name),
			position = COALESCE($8, position),
			city = COALESCE($9, city),
			state = COALESCE($10, state),
			origin = COALESCE($11, origin),
			notes = COALESCE($12, notes),
			assigned_to = COALESCE($13, assigned_to),
			is_opted_out = CASE
				WHEN NULLIF($17, '') IN ('revoked', 'opted_out') THEN true
				WHEN NULLIF($17, '') = 'granted' THEN false
				ELSE COALESCE($14, is_opted_out)
			END,
			opted_out_at = CASE
				WHEN NULLIF($17, '') IN ('revoked', 'opted_out') THEN COALESCE(opted_out_at, NOW())
				WHEN NULLIF($17, '') = 'granted' THEN NULL
				WHEN COALESCE($14, false) = true THEN COALESCE(opted_out_at, NOW())
				WHEN $14 = false THEN NULL
				ELSE opted_out_at
			END,
			opt_out_reason = COALESCE($15, opt_out_reason),
			opt_out_source = COALESCE($16, opt_out_source),
			consent_status = COALESCE(NULLIF($17, ''), consent_status),
			consent_source = COALESCE($18, consent_source),
			consent_text = COALESCE($19, consent_text),
			consent_given_at = CASE WHEN NULLIF($17, '') = 'granted' THEN COALESCE(consent_given_at, NOW()) ELSE consent_given_at END,
			consent_revoked_at = CASE WHEN NULLIF($17, '') IN ('revoked', 'opted_out') THEN COALESCE(consent_revoked_at, NOW()) WHEN NULLIF($17, '') = 'granted' THEN NULL ELSE consent_revoked_at END,
			updated_at = NOW()
		WHERE id = $1 AND company_id = $2
	`, contactID, companyID, req.Name, req.Phone, req.Email, req.CustomerCompanyID, req.CompanyName,
		req.Position, req.City, req.State, req.Origin, req.Notes, req.AssignedTo, req.IsOptedOut, req.OptOutReason, req.OptOutSource,
		stringPtrValue(req.ConsentStatus), req.ConsentSource, req.ConsentText)
	if err != nil {
		var dbErr *pq.Error
		if errors.As(err, &dbErr) && dbErr.Code == "23505" {
			return nil, ErrContactPhoneInUse
		}
		return nil, fmt.Errorf("failed to update contact: %w", err)
	}
	if req.CustomerCompanyID != nil && *req.CustomerCompanyID != currentCompany {
		applyContactSLA(s.db, companyID, contactID)
	}

	return s.GetContactByID(contactID, companyID)
}

// DeleteContact soft-deletes a contact
func (s *ContactService) DeleteContact(contactID, companyID string) error {
	_, err := s.DeleteContacts([]string{contactID}, companyID)
	return err
}

// DeleteContacts deletes a bounded batch while always scoping it to the
// caller's tenant. IDs are supplied as UUIDs by the handler before reaching
// this query, so the array cast cannot turn into an injected SQL fragment.
func (s *ContactService) DeleteContacts(contactIDs []string, companyID string) (int64, error) {
	if len(contactIDs) == 0 {
		return 0, nil
	}

	ids := "{" + strings.Join(contactIDs, ",") + "}"
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	// Contacts are intentionally removable even after they participated in
	// sales, campaigns, calls or automations. Preserve the historical records
	// where possible, but detach the deleted contact first so restrictive FKs
	// cannot turn a whole bulk operation into a 500 response.
	cleanup := []struct {
		table string
		query string
		args  []interface{}
	}{
		{"campaign_contacts", `DELETE FROM campaign_contacts cc
		  USING campaigns campaign
		  WHERE cc.campaign_id = campaign.id AND campaign.company_id = $1
		    AND cc.contact_id = ANY($2::uuid[])`, []interface{}{companyID, ids}},
		{"deals", `UPDATE deals SET contact_id = NULL
		  WHERE company_id = $1 AND contact_id = ANY($2::uuid[])`, []interface{}{companyID, ids}},
		{"calls", `UPDATE calls SET contact_id = NULL
		  WHERE company_id = $1 AND contact_id = ANY($2::uuid[])`, []interface{}{companyID, ids}},
		{"call_records", `UPDATE call_records SET contact_id = NULL
		  WHERE company_id = $1 AND contact_id = ANY($2::uuid[])`, []interface{}{companyID, ids}},
		{"bot_executions", `UPDATE bot_executions execution SET contact_id = NULL,
		    context = COALESCE(execution.context, '{}'::jsonb) - 'variables' - 'last_response' - 'external_result'
		  FROM bot_flows flow
		  WHERE execution.flow_id = flow.id AND flow.company_id = $1
		    AND execution.contact_id = ANY($2::uuid[])`, []interface{}{companyID, ids}},
		{"data_subject_requests", `UPDATE data_subject_requests SET contact_id = NULL
		  WHERE company_id = $1 AND contact_id = ANY($2::uuid[])`, []interface{}{companyID, ids}},
		{"contact_merge_history", `DELETE FROM contact_merge_history
		  WHERE company_id = $1 AND primary_contact_id = ANY($2::uuid[])`, []interface{}{companyID, ids}},
	}
	for _, statement := range cleanup {
		if err := execContactCleanupIfTableExists(tx, statement.table, statement.query, statement.args...); err != nil {
			return 0, fmt.Errorf("unlink contact references in %s: %w", statement.table, err)
		}
	}

	// Deleting a contact can cascade to its conversations. These nullable
	// references can block that cascade even when their contact_id is NULL.
	for _, reference := range []struct{ table, scope string }{
		{"deals", "record.company_id = $1"},
		{"calls", "record.company_id = $1"},
		{"bot_executions", "EXISTS (SELECT 1 FROM bot_flows flow WHERE flow.id = record.flow_id AND flow.company_id = $1)"},
	} {
		query := fmt.Sprintf(`
			UPDATE %s AS record SET conversation_id = NULL
			FROM conversations AS conv
			JOIN contacts AS contact ON contact.id = conv.contact_id AND contact.company_id = conv.company_id
			WHERE record.conversation_id = conv.id AND conv.company_id = $1
			  AND contact.id = ANY($2::uuid[]) AND %s
		`, reference.table, reference.scope)
		if err := execContactCleanupIfTableExists(tx, reference.table, query, companyID, ids); err != nil {
			return 0, fmt.Errorf("unlink conversation references in %s: %w", reference.table, err)
		}
	}

	result, err := tx.Exec(`
		DELETE FROM contacts
		WHERE company_id = $1 AND id = ANY($2::uuid[])
	`, companyID, ids)
	if err != nil {
		return 0, fmt.Errorf("delete contact rows: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deleted, nil
}

// execContactCleanupIfTableExists keeps deletion compatible with databases
// created before optional modules (telephony, privacy or merge history) were
// introduced. Core tables still use the same safe cleanup path.
func execContactCleanupIfTableExists(tx *sql.Tx, tableName, query string, args ...interface{}) error {
	var exists bool
	if err := tx.QueryRow("SELECT to_regclass($1) IS NOT NULL", "public."+tableName).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return nil
	}
	_, err := tx.Exec(query, args...)
	return err
}

// AddTagToContact adds a tag to a contact in the same company.
// ErrContactOrTagNotFound means one of them is missing or belongs to another company.
var ErrContactOrTagNotFound = errors.New("contact or tag not found")

func (s *ContactService) AddTagToContact(contactID, tagID, companyID string) error {
	result, err := s.db.Exec(`
		INSERT INTO contact_tags (contact_id, tag_id)
		SELECT c.id, t.id
		FROM contacts c
		JOIN tags t ON t.id = $2 AND t.company_id = $3
		WHERE c.id = $1 AND c.company_id = $3
		ON CONFLICT DO NOTHING
	`, contactID, tagID, companyID)
	if err != nil {
		return err
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		var validAssociation bool
		err = s.db.QueryRow(`
			SELECT EXISTS(
				SELECT 1
				FROM contacts c
				JOIN tags t ON t.id = $2 AND t.company_id = $3
				WHERE c.id = $1 AND c.company_id = $3
			)
		`, contactID, tagID, companyID).Scan(&validAssociation)
		if err != nil {
			return err
		}
		if !validAssociation {
			return ErrContactOrTagNotFound
		}
	}
	return nil
}

// RemoveTagFromContact removes a tag from a contact in the same company.
func (s *ContactService) RemoveTagFromContact(contactID, tagID, companyID string) error {
	_, err := s.db.Exec(`
		DELETE FROM contact_tags ct
		USING contacts c, tags t
		WHERE ct.contact_id = c.id AND ct.tag_id = t.id
		  AND c.id = $1 AND t.id = $2
		  AND c.company_id = $3 AND t.company_id = $3
	`, contactID, tagID, companyID)
	return err
}

// ReplaceContactTags replaces all tags while validating contact and tag ownership.
func (s *ContactService) ReplaceContactTags(contactID, companyID string, tagIDs []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var contactExists bool
	if err := tx.QueryRow(
		"SELECT EXISTS(SELECT 1 FROM contacts WHERE id = $1 AND company_id = $2)",
		contactID, companyID,
	).Scan(&contactExists); err != nil {
		return err
	}
	if !contactExists {
		return fmt.Errorf("contact not found")
	}

	if _, err := tx.Exec("DELETE FROM contact_tags WHERE contact_id = $1", contactID); err != nil {
		return err
	}
	if len(tagIDs) > 0 {
		result, err := tx.Exec(`
			INSERT INTO contact_tags (contact_id, tag_id)
			SELECT $1, id FROM tags
			WHERE company_id = $2 AND id = ANY($3::uuid[])
			ON CONFLICT DO NOTHING
		`, contactID, companyID, "{"+strings.Join(tagIDs, ",")+"}")
		if err != nil {
			return err
		}
		affected, _ := result.RowsAffected()
		if affected != int64(len(tagIDs)) {
			return fmt.Errorf("one or more tags are invalid")
		}
	}
	return tx.Commit()
}

func stringPtrValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
