package handlers

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestPrivacyRequestsAndConsent(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	_, contact := e.conversation("open")

	e.ok(admin, "PUT", "/api/contacts/"+contact+"/channel-consents", map[string]string{"channel": "whatsapp", "status": "granted"})
	if got := e.text(`SELECT status || (given_at IS NOT NULL) FROM contact_channel_consents WHERE contact_id = $1`, contact); got != "grantedtrue" {
		t.Fatalf("consent = %q", got)
	}

	request := uuid.NewString()
	e.exec(`INSERT INTO data_subject_requests (id, company_id, contact_id, request_type, status, notes, due_at) VALUES ($1, $2, $3, 'access', 'open', 'pediu por e-mail', NOW())`, request, e.company, contact)
	e.ok(admin, "PUT", "/api/privacy/requests/"+request, map[string]string{"status": "completed"})
	if got := e.text(`SELECT status || '|' || notes || '|' || (completed_at IS NOT NULL) FROM data_subject_requests WHERE id = $1`, request); got != "completed|pediu por e-mail|true" {
		t.Fatalf("request = %q", got)
	}

	e.exec(`UPDATE contacts SET glpi_cnpj = '11222333000181', glpi_entity_name = 'ACME', created_at = NOW() - INTERVAL '900 days', updated_at = NOW() - INTERVAL '900 days' WHERE id = $1`, contact)
	e.exec(`UPDATE conversations SET status = 'resolved', last_message_at = NOW() - INTERVAL '900 days', updated_at = NOW() - INTERVAL '900 days' WHERE contact_id = $1`, contact)
	e.exec(`INSERT INTO data_retention_policies (id, company_id, resource_type, retention_days, action, is_active) VALUES ($1, $2, 'inactive_contacts', 365, 'anonymize', true)`, uuid.NewString(), e.company)
	if err := runRetentionPolicy(context.Background(), e.db, e.company); err != nil {
		t.Fatal(err)
	}
	if got := e.text(`SELECT name || COALESCE(glpi_cnpj, '-') || COALESCE(glpi_entity_name, '-') FROM contacts WHERE id = $1`, contact); got != "Contato anonimizado--" {
		t.Fatalf("anonymized contact = %q", got)
	}
}

func TestAuditSurvivesUserDeletion(t *testing.T) {
	e := newEnv(t)
	super, admin, gone := e.user("super-admin"), e.user("admin"), e.user("admin")
	for _, user := range []string{gone, admin} {
		conversation, _ := e.conversation("open")
		e.ok(user, "POST", "/api/conversations/"+conversation+"/transfer", map[string]string{"user_id": admin})
	}
	if out := e.ok(admin, "GET", "/api/dashboard?period=today", nil); !strings.Contains(fmt.Sprint(out["raw"]), `"transfers":2`) {
		t.Fatalf("dashboard does not count the transfers: %v", out["raw"])
	}
	e.ok(super, "DELETE", "/api/admin/users/"+gone, nil)
	if got := e.text(`SELECT COUNT(*) FROM audit_logs WHERE company_id = $1 AND user_id IS NULL AND actor_id = $2`, e.company, gone); got != "1" {
		t.Fatalf("entries of the deleted user = %s", got)
	}
	out := e.ok(admin, "GET", "/api/audit-logs/verify", nil)
	if out["valid"] != true || out["unverifiable"] != float64(0) {
		t.Fatalf("verify: %v", out["raw"])
	}

	// Entries orphaned before actor_id existed do not raise a false alarm...
	e.exec(`UPDATE audit_logs SET actor_id = NULL WHERE company_id = $1 AND user_id IS NULL AND actor_id = $2`, e.company, gone)
	if out := e.ok(admin, "GET", "/api/audit-logs/verify", nil); out["unverifiable"] != float64(1) {
		t.Fatalf("verify: %v", out["raw"])
	}
	// ...and tampering still does.
	e.exec(`UPDATE audit_logs SET action = 'x' WHERE company_id = $1 AND user_id = $2`, e.company, admin)
	if status, out := e.call(admin, "GET", "/api/audit-logs/verify", nil); status == 200 {
		t.Fatalf("tampered log accepted: %v", out["raw"])
	}
}

func TestInternalNotesAndLinks(t *testing.T) {
	e := newEnv(t)
	admin, agent := e.user("admin"), e.user("agent")
	conversation, _ := e.conversation("resolved")
	e.exec(`UPDATE conversations SET last_message_preview = 'do cliente', assigned_to = $2, first_response_due_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, conversation, agent)

	e.ok(admin, "POST", "/api/conversations/"+conversation+"/messages/text", map[string]interface{}{"content": "@Nome agent veja isto", "is_private": true})
	if got := e.text(`SELECT last_message_preview || (first_response_at IS NULL) FROM conversations WHERE id = $1`, conversation); got != "do clientetrue" {
		t.Fatalf("the note was treated as an answer: %q", got)
	}
	list := func(user, query string) string {
		return fmt.Sprint(e.ok(user, "GET", "/api/conversations?"+query, nil)["raw"])
	}
	if !strings.Contains(list(agent, "mentions=true"), conversation) || strings.Contains(list(admin, "mentions=true"), conversation) {
		t.Fatal("the mention filter is wrong")
	}
	if !strings.Contains(list(admin, "search="+strings.ToUpper(conversation[:8])), conversation) {
		t.Fatal("the conversation was not found by its protocol")
	}
	e.ok(agent, "GET", "/api/conversations/"+conversation, nil)

	// Answered: the first response deadline no longer raises an alert.
	e.exec(`UPDATE conversations SET status = 'open' WHERE id = $1`, conversation)
	if got := len(fetchPersonalSLAAlerts(e.db, e.company, agent)); got != 1 {
		t.Fatalf("alerts before the answer = %d", got)
	}
	e.exec(`UPDATE conversations SET first_response_at = NOW() - INTERVAL '2 hours' WHERE id = $1`, conversation)
	if got := len(fetchPersonalSLAAlerts(e.db, e.company, agent)); got != 0 {
		t.Fatalf("alerts after the answer = %d", got)
	}
}

func TestDashboardUsesBrazilianTime(t *testing.T) {
	e := newEnv(t)
	if got := e.text(`SELECT to_char(` + brazilToday + ` AT TIME ZONE 'America/Sao_Paulo', 'HH24:MI')`); got != "00:00" {
		t.Fatalf("today starts at %s", got)
	}
	if got := e.text(`SELECT ` + brazilHour + ` FROM (SELECT TIMESTAMP '2026-12-16 02:30' AS created_at) m`); got != "23:00" {
		t.Fatalf("02:30 UTC is shown as %s", got)
	}
	// created_at has no time zone; it is compared as UTC.
	if got := e.text(`SELECT (TIMESTAMP '2026-12-16 03:00' >= TIMESTAMPTZ '2026-12-16 00:00-03') AND NOT (TIMESTAMP '2026-12-16 02:59' >= TIMESTAMPTZ '2026-12-16 00:00-03')`); got != "true" {
		t.Fatal("the day does not turn at midnight in Brazil")
	}
}
