package services

import (
	"database/sql"
	"log"
)

// ApplyConversationSLA links the conversation to the contact's company and sets
// its deadlines. Every place that opens a conversation has to call it: the ones
// the customer started used to have no company and no deadline at all.
func ApplyConversationSLA(db *sql.DB, companyID, conversationID string) {
	if _, err := db.Exec(`
		WITH conversation_company AS (
			SELECT conv.id, COALESCE(conv.customer_company_id, ct.customer_company_id) AS effective_company_id
			FROM conversations conv
			JOIN contacts ct ON ct.id = conv.contact_id
			WHERE conv.id = $1 AND conv.company_id = $2
		)
		UPDATE conversations conv
		SET customer_company_id = conversation_company.effective_company_id,
		    first_response_due_at = conv.created_at + (cc.initial_response_sla_minutes || ' minutes')::interval,
		    resolution_due_at = conv.created_at + (cc.resolution_sla_minutes || ' minutes')::interval
		FROM conversation_company
		LEFT JOIN customer_companies cc ON cc.id = conversation_company.effective_company_id
		WHERE conv.id = conversation_company.id
	`, conversationID, companyID); err != nil {
		log.Printf("[SLA] failed to apply SLA for conversation %s company %s: %v", conversationID, companyID, err)
	}
}

// applyContactSLA takes a change of the contact's company to the conversations
// still open.
func applyContactSLA(db *sql.DB, companyID, contactID string) {
	if _, err := db.Exec(`
		UPDATE conversations conv
		SET customer_company_id = ct.customer_company_id,
		    first_response_due_at = conv.created_at + (cc.initial_response_sla_minutes || ' minutes')::interval,
		    resolution_due_at = conv.created_at + (cc.resolution_sla_minutes || ' minutes')::interval
		FROM contacts ct
		LEFT JOIN customer_companies cc ON cc.id = ct.customer_company_id
		WHERE ct.id = $1 AND conv.contact_id = ct.id AND conv.company_id = $2 AND conv.status <> 'resolved'
	`, contactID, companyID); err != nil {
		log.Printf("[SLA] failed to apply SLA for contact %s company %s: %v", contactID, companyID, err)
	}
}
