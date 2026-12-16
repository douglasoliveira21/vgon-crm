package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

func TestWhatsAppEventsAndChannels(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	failing := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "findContacts"):
			fmt.Fprint(w, `[{"remoteJid":"123456789012345@lid","pushName":"Fantasma"},
				{"remoteJid":"223456789012345@lid","remoteJidAlt":"5531966665555@s.whatsapp.net","pushName":"Com telefone"},
				{"remoteJid":"5531988887777@s.whatsapp.net","pushName":"Real"}]`)
		case failing:
			w.WriteHeader(500)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer server.Close()
	e.svc.Config.EvolutionAPIURL = server.URL

	channel, instance := uuid.NewString(), uuid.NewString()
	name := "i" + instance
	e.exec(`INSERT INTO channels (id, company_id, name, type, status, is_active) VALUES ($1, $2, 'Z', 'whatsapp', 'connected', true)`, channel, e.company)
	e.exec(`INSERT INTO whatsapp_instances (id, company_id, channel_id, instance_name, status) VALUES ($1, $2, $3, $4, 'connected')`, instance, e.company, channel, name)

	incoming := func(id string, message map[string]interface{}) {
		e.svc.Evolution.HandleWebhook(name, map[string]interface{}{"event": "messages.upsert", "data": map[string]interface{}{
			"key": map[string]interface{}{"fromMe": false, "remoteJid": "5531977776666@s.whatsapp.net", "id": id}, "message": message}})
	}
	incoming("r"+instance, map[string]interface{}{"reactionMessage": map[string]interface{}{"text": "👍"}})
	if count := e.text(`SELECT COUNT(*) FROM conversations WHERE company_id = $1`, e.company); count != "0" {
		t.Fatalf("a reaction opened %s conversations", count)
	}
	incoming("m"+instance, map[string]interface{}{"conversation": "oi"})
	status := func(value interface{}) string {
		e.svc.Evolution.HandleWebhook(name, map[string]interface{}{"event": "messages.update", "data": map[string]interface{}{"keyId": "m" + instance, "status": value}})
		return e.text(`SELECT status FROM messages WHERE external_id = $1`, "m"+instance)
	}
	e.exec(`UPDATE messages SET status = 'sent' WHERE external_id = $1`, "m"+instance)
	for _, step := range []struct {
		value interface{}
		want  string
	}{{"SERVER_ACK", "sent"}, {"ERROR", "failed"}, {float64(3), "delivered"}, {"ERROR", "delivered"}, {"READ", "read"}, {"DELIVERY_ACK", "read"}} {
		if got := status(step.value); got != step.want {
			t.Fatalf("after %v: %s, want %s", step.value, got, step.want)
		}
	}

	// A campaign message refused by WhatsApp counts as a failure.
	campaign, recipient := uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO campaigns (id, company_id, name, status) VALUES ($1, $2, 'C', 'completed')`, campaign, e.company)
	e.exec(`INSERT INTO campaign_contacts (id, campaign_id, contact_id, status) SELECT $1, $2, id, 'sent' FROM contacts WHERE company_id = $3 LIMIT 1`, recipient, campaign, e.company)
	e.exec(`INSERT INTO campaign_contact_messages (id, campaign_id, campaign_contact_id, item_index, external_id, status) VALUES (uuid_generate_v4(), $1, $2, 0, $3, 'sent')`, campaign, recipient, "c"+instance)
	e.svc.Evolution.HandleWebhook(name, map[string]interface{}{"event": "messages.update", "data": map[string]interface{}{"keyId": "c" + instance, "status": "ERROR"}})
	if got := e.text(`SELECT cc.status || c.failed_count FROM campaign_contacts cc JOIN campaigns c ON c.id = cc.campaign_id WHERE cc.id = $1`, recipient); got != "failed1" {
		t.Fatalf("campaign recipient: %s", got)
	}

	e.ok(admin, "POST", "/api/whatsapp/instances/"+instance+"/sync-contacts", nil)
	if phones := e.text(`SELECT string_agg(phone, ',' ORDER BY phone) FROM contacts WHERE company_id = $1`, e.company); phones != "5531966665555,5531977776666,5531988887777" {
		t.Fatalf("synced phones: %s", phones)
	}

	if code, _ := e.call(admin, "POST", "/api/whatsapp/instances/"+instance+"/disconnect", nil); code < 400 {
		t.Fatalf("failed disconnect answered %d", code)
	}
	if code, _ := e.call(admin, "DELETE", "/api/whatsapp/instances/"+instance, nil); code < 400 {
		t.Fatalf("failed removal answered %d", code)
	}
	state := `SELECT status || is_active || (SELECT COUNT(*) FROM whatsapp_instances WHERE channel_id = ch.id) FROM channels ch WHERE id = $1`
	if got := e.text(state, channel); got != "connectedtrue1" {
		t.Fatalf("after failures: %s", got)
	}
	failing = false
	e.exec(`UPDATE companies SET max_channels = 1 WHERE id = $1`, e.company)
	if code, out := e.call(admin, "POST", "/api/whatsapp/instances", fiber.Map{"instance_name": "a" + instance}); code < 400 || !strings.Contains(fmt.Sprint(out["error"]), "Limite de canais") {
		t.Fatalf("over the limit: %d %v", code, out["raw"])
	}
	e.ok(admin, "DELETE", "/api/whatsapp/instances/"+instance, nil)
	if got := e.text(state, channel); got != "disconnectedfalse0" {
		t.Fatalf("after removal: %s", got)
	}
	e.ok(admin, "POST", "/api/whatsapp/instances", fiber.Map{"instance_name": "b" + instance})
}

func TestMergeKeepsRefusalAndDetails(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	company := e.ok(admin, "POST", "/api/customer-companies", fiber.Map{"name": "Emp"})["id"].(string)
	merge := func(primaryStatus, duplicateStatus string) string {
		t.Helper()
		ids := []string{uuid.NewString(), uuid.NewString()}
		for i, status := range []string{primaryStatus, duplicateStatus} {
			e.exec(`INSERT INTO contacts (id, company_id, name, consent_status, is_opted_out, consent_source) VALUES ($1, $2, 'X', $3::text, $3::text IN ('revoked', 'opted_out'), $4)`, ids[i], e.company, status, fmt.Sprint("s", i))
			e.exec(`INSERT INTO contact_channel_consents (id, company_id, contact_id, channel, purpose, status) VALUES (uuid_generate_v4(), $1, $2, 'marketing', 'marketing', $3)`, e.company, ids[i], status)
		}
		e.exec(`UPDATE contacts SET is_blocked = true, city = 'BH', glpi_cnpj = '1', glpi_entity_id = 7, customer_company_id = $2 WHERE id = $1`, ids[1], company)
		e.ok(admin, "POST", "/api/contacts/"+ids[0]+"/merge", fiber.Map{"duplicate_id": ids[1]})
		if kept := e.text(`SELECT is_blocked::text || city || glpi_cnpj || glpi_entity_id || customer_company_id FROM contacts WHERE id = $1`, ids[0]); kept != "trueBH17"+company {
			t.Fatalf("details after merge: %s", kept)
		}
		return e.text(`SELECT consent_status || ' ' || is_opted_out || ' ' || consent_source || ' ' || (SELECT status FROM contact_channel_consents WHERE contact_id = contacts.id) FROM contacts WHERE id = $1`, ids[0])
	}
	for _, test := range [][3]string{
		{"granted", "opted_out", "opted_out true s1 opted_out"},
		{"unknown", "revoked", "revoked true s1 revoked"},
		{"opted_out", "granted", "opted_out true s0 opted_out"},
		{"unknown", "granted", "granted false s1 granted"},
		{"granted", "unknown", "granted false s0 granted"},
	} {
		if got := merge(test[0], test[1]); got != test[2] {
			t.Fatalf("%s + %s = %s, want %s", test[0], test[1], got, test[2])
		}
	}

	contact := e.ok(admin, "POST", "/api/contacts", fiber.Map{"name": "P", "customer_company_id": company})["id"].(string)
	linked := func() string {
		return e.text(`SELECT customer_company_id IS NOT NULL FROM contacts WHERE id = $1`, contact)
	}
	e.ok(admin, "PUT", "/api/contacts/"+contact, fiber.Map{"name": "Q"})
	if linked() != "true" {
		t.Fatal("an omitted company was unlinked")
	}
	e.ok(admin, "PUT", "/api/contacts/"+contact, fiber.Map{"customer_company_id": ""})
	if linked() != "false" {
		t.Fatal("the company is still linked")
	}
}

func TestCampaignSkipsUnreachable(t *testing.T) {
	e := newEnv(t)
	campaign := uuid.NewString()
	e.exec(`INSERT INTO campaigns (id, company_id, name, status, message_content, message_type) VALUES ($1, $2, 'C', 'sending', 'oi', 'text')`, campaign, e.company)
	for _, phone := range []interface{}{nil, "", "5531955554444"} {
		contact := uuid.NewString()
		e.exec(`INSERT INTO contacts (id, company_id, name, phone) VALUES ($1, $2, 'C', $3)`, contact, e.company, phone)
		e.exec(`INSERT INTO campaign_contacts (id, campaign_id, contact_id, status) VALUES (uuid_generate_v4(), $1, $2, 'pending')`, campaign, contact)
	}
	e.exec(`INSERT INTO contact_channel_consents (id, company_id, contact_id, channel, purpose, status)
		SELECT uuid_generate_v4(), company_id, id, 'marketing', 'marketing', 'revoked' FROM contacts WHERE company_id = $1 AND phone = '5531955554444'`, e.company)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runCampaignSender(ctx, e.svc, campaign, e.company, "x"); err != nil {
		t.Fatalf("the campaign kept waiting: %v", err)
	}
	if got := e.text(`SELECT status || failed_count FROM campaigns WHERE id = $1`, campaign); got != "completed3" {
		t.Fatalf("campaign: %s", got)
	}
}

func TestSupportSessionIsNotRenewedAsAdministrator(t *testing.T) {
	e := newEnv(t)
	super := e.user("super-admin")
	refresh := "crm_refresh=" + e.tokens["refresh:"+super]
	if status, _ := e.call("", "POST", "/api/auth/refresh", fiber.Map{}, "Cookie", refresh+"; crm_support=1"); status != 401 {
		t.Fatalf("renewed during support access: %d", status)
	}
	if status, _ := e.call("", "POST", "/api/auth/refresh", fiber.Map{}, "Cookie", refresh); status != 200 {
		t.Fatalf("ordinary renewal: %d", status)
	}

	other := e.user("agent")
	e.exec(`UPDATE refresh_tokens SET revoked_at = NOW() WHERE user_id = $1`, other)
	out := e.ok(super, "GET", "/api/admin/sessions", nil)
	if strings.Contains(fmt.Sprint(out["raw"]), other) {
		t.Fatal("a closed session is still listed")
	}
}
