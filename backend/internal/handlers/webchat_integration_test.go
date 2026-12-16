package handlers

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evocrm/backend/internal/config"
	"github.com/evocrm/backend/internal/database"
	"github.com/evocrm/backend/internal/services"
	"github.com/evocrm/backend/internal/websocket"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

func TestAttendantRepliesToWebchat(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := database.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	wd, _ := os.Getwd()
	if err := os.Chdir("../.."); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	if err := database.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	hub := websocket.NewHub()
	go hub.Run()
	svc := services.NewContainer(db, nil, &config.Config{JWTSecret: "test"}, hub)

	company, user, channel, contact, conv, widget := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, stmt := range []struct {
		query string
		args  []interface{}
	}{
		{`INSERT INTO companies (id, name, slug) VALUES ($1, 'Teste', $2)`, []interface{}{company, company}},
		{`INSERT INTO users (id, company_id, name, email, password_hash) VALUES ($1, $2, 'Ana', $3, 'x')`, []interface{}{user, company, user + "@example.test"}},
		{`INSERT INTO channels (id, company_id, name, type, status, is_active) VALUES ($1, $2, 'Site', 'webchat', 'connected', true)`, []interface{}{channel, company}},
		{`INSERT INTO contacts (id, company_id, name) VALUES ($1, $2, 'Visitante')`, []interface{}{contact, company}},
		{`INSERT INTO conversations (id, company_id, contact_id, channel_id, status) VALUES ($1, $2, $3, $4, 'open')`, []interface{}{conv, company, contact, channel}},
		{`INSERT INTO widgets (id, company_id, name, is_active) VALUES ($1, $2, 'Site', true)`, []interface{}{widget, company}},
	} {
		if _, err := db.Exec(stmt.query, stmt.args...); err != nil {
			t.Fatalf("%s: %v", stmt.query, err)
		}
	}

	app := fiber.New()
	auth := func(c *fiber.Ctx) error {
		c.Locals("company_id", company)
		c.Locals("user_id", user)
		return c.Next()
	}
	app.Post("/c/:id/text", auth, SendTextMessage(svc))
	app.Post("/c/:id/media", auth, SendMediaMessage(svc))
	app.Get("/w/:id/messages", GetWidgetMessages(svc))
	app.Get("/api/media/:messageId", MediaProxy(svc))

	for path, body := range map[string]string{
		"text":  `{"content":"Olá, sou a Ana"}`,
		"media": `{"media_base64":"data:text/plain;base64,b2xh","media_type":"document","file_name":"nota.txt"}`,
	} {
		req := httptest.NewRequest("POST", "/c/"+conv+"/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req, 5000)
		if err != nil {
			t.Fatal(err)
		}
		if raw, _ := io.ReadAll(resp.Body); resp.StatusCode != 201 {
			t.Fatalf("%s: status %d: %s", path, resp.StatusCode, raw)
		}
	}
	var stored string
	if err := db.QueryRow(`SELECT media_url FROM messages WHERE conversation_id = $1 AND message_type = 'document'`, conv).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(filepath.Join("/app/uploads", filepath.Base(stored)))

	var failed int
	db.QueryRow(`SELECT COUNT(*) FROM messages WHERE conversation_id = $1 AND status = 'failed'`, conv).Scan(&failed)
	if failed != 0 {
		t.Fatalf("%d replies marked as failed", failed)
	}

	// What the visitor's browser receives.
	token, err := svc.Auth.CreateWidgetSession(widget, conv, "visitor")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/w/"+widget+"/messages?visitor_id=visitor&conversation_id="+conv, nil)
	req.Header.Set("X-Widget-Session", token)
	resp, err := app.Test(req, 5000)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Messages []struct {
			Content  string `json:"content"`
			MediaURL string `json:"media_url"`
		} `json:"messages"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if len(out.Messages) != 2 {
		t.Fatalf("visitor sees %d messages, want 2", len(out.Messages))
	}
	for _, message := range out.Messages {
		if message.MediaURL == "" {
			continue
		}
		resp, err := app.Test(httptest.NewRequest("GET", message.MediaURL, nil), 5000)
		if err != nil {
			t.Fatal(err)
		}
		if raw, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 || string(raw) != "ola" {
			t.Fatalf("visitor cannot open the file: %d %s", resp.StatusCode, raw)
		}
		return
	}
	t.Fatal("visitor got no file link")
}
