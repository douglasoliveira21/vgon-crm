package handlers

import (
	"fmt"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

func TestWidgetPhoneAndOrder(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	create := func(name string) string {
		return e.ok(admin, "POST", "/api/widgets", fiber.Map{"name": name, "primary_color": "#111111", "greeting_message": "a", "position": "bottom-left"})["id"].(string)
	}
	first := create("A")
	create("B")
	e.ok(admin, "PUT", "/api/widgets/"+first, fiber.Map{"name": "A", "primary_color": "#333333", "greeting_message": "a", "position": "bottom-left", "is_active": true})
	if got := e.ok(admin, "GET", "/api/widgets", nil)["widgets"].([]interface{})[0].(map[string]interface{})["id"]; got != first {
		t.Fatal("saving a widget changed their order")
	}

	e.exec(`INSERT INTO contacts (id, company_id, name, phone) VALUES ($1, $2, 'Cliente', '553177776666')`, uuid.NewString(), e.company)
	send := func(phone string) string {
		visitor := uuid.NewString()
		e.ok("", "POST", "/api/widget/"+first+"/message", fiber.Map{"visitor_id": visitor, "name": "V", "phone": phone, "message": "oi"})
		return e.text(`SELECT COALESCE(phone, '-') || ' ' || (custom_fields->>'telefone_informado') FROM contacts WHERE custom_fields->>'visitor_id' = $1`, visitor)
	}
	if got := send("(31) 97777-6666"); got != "- (31) 97777-6666" {
		t.Fatalf("known phone: %s", got)
	}
	if notes := e.text(`SELECT COUNT(*) FROM messages WHERE company_id = $1 AND is_private`, e.company); notes != "1" {
		t.Fatalf("identity notes: %s", notes)
	}
	if got := send("(31) 96666-5555"); got != "5531966665555 (31) 96666-5555" {
		t.Fatalf("new phone: %s", got)
	}
	if got := send("123"); got != "- 123" {
		t.Fatalf("not a phone: %s", got)
	}
}

func TestSimulatorAcceptsMenusThatRepeat(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	simulate := func(middle string) interface{} {
		id := e.ok(admin, "POST", "/api/bot-flows", fiber.Map{"name": "f", "trigger_type": "new_conversation",
			"nodes": []fiber.Map{{"id": "t", "type": "trigger_new_conversation"}, {"id": "m", "type": middle}, {"id": "x", "type": "send_message"}},
			"edges": []fiber.Map{{"source": "t", "target": "m"}, {"source": "m", "target": "x"}, {"source": "x", "target": "m"}}})["id"].(string)
		return e.ok(admin, "POST", "/api/bot-flows/"+id+"/simulate", nil)["valid"]
	}
	if simulate("ask_options") != true {
		t.Fatal("a menu that repeats was refused")
	}
	if simulate("send_message") != false {
		t.Fatal("an endless loop was accepted")
	}
}

func TestTeamMembersAndAnnouncements(t *testing.T) {
	e := newEnv(t)
	admin, agent, supervisor := e.user("admin"), e.user("agent"), e.user("supervisor")
	team := uuid.NewString()
	e.exec(`INSERT INTO teams (id, company_id, name) VALUES ($1, $2, 'T')`, team, e.company)
	path := "/api/teams/" + team + "/members"
	e.ok(admin, "POST", path, fiber.Map{"user_id": agent, "is_supervisor": true})
	members := func() string { return fmt.Sprint(e.ok(admin, "GET", path, nil)["members"]) }
	if got := members(); !strings.Contains(got, agent) || !strings.Contains(got, "is_supervisor:true") {
		t.Fatalf("members: %s", got)
	}
	for _, user := range []string{agent, supervisor} {
		if code, _ := e.call(user, "GET", path, nil); code != 403 {
			t.Fatalf("members visible to who doesn't manage the team: %d", code)
		}
	}
	e.ok(admin, "DELETE", path+"/"+agent, nil)
	if got := members(); got != "[]" {
		t.Fatalf("after removal: %s", got)
	}

	notice := fiber.Map{"title": "Aviso", "content": "Reunião"}
	if code, _ := e.call(agent, "POST", "/api/announcements", notice); code != 403 {
		t.Fatalf("agent published: %d", code)
	}
	if code, _ := e.call(admin, "POST", "/api/announcements", fiber.Map{"title": " "}); code != 400 {
		t.Fatalf("empty announcement: %d", code)
	}
	id := e.ok(admin, "POST", "/api/announcements", notice)["id"].(string)
	if got := fmt.Sprint(e.ok(agent, "GET", "/api/announcements", nil)["announcements"]); !strings.Contains(got, "Reunião") {
		t.Fatalf("announcements: %s", got)
	}
	e.ok(agent, "POST", "/api/announcements/"+id+"/read", nil)
	e.ok(admin, "DELETE", "/api/announcements/"+id, nil)
	if got := fmt.Sprint(e.ok(agent, "GET", "/api/announcements", nil)["announcements"]); strings.Contains(got, "Reunião") {
		t.Fatalf("announcement still there: %s", got)
	}

	// Whoever wrote an announcement can still be deleted.
	e.ok(admin, "POST", "/api/announcements", notice)
	e.ok(e.user("super-admin"), "DELETE", "/api/admin/users/"+admin, nil)
}
