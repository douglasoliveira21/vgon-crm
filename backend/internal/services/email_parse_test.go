package services

import (
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/evocrm/backend/internal/config"
	"github.com/evocrm/backend/internal/database"
	"github.com/evocrm/backend/internal/websocket"
	"github.com/google/uuid"
)

func TestParseRawEmailDecodesContent(t *testing.T) {
	head := "From: =?iso-8859-1?Q?Jo=E3o?= <Joao@Example.com>\r\nSubject: =?windows-1252?Q?Or=E7amento?=\r\nMessage-ID: <abc@x>\r\n"
	multipartBody := head + "Content-Type: multipart/mixed; boundary=out\r\n\r\n" +
		"--out\r\nContent-Type: multipart/alternative; boundary=in\r\n\r\n" +
		"--in\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nOl=C3=A1, tudo bem?\r\n\r\nEm qua., 16 de dez. de 2026 =C3=A0s 10:00, Loja <a@b.c>\r\nescreveu:\r\n\r\n> antigo\r\n" +
		"--in\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>html</p>\r\n--in--\r\n" +
		"--out\r\nContent-Type: application/pdf; name=\"nota.pdf\"\r\nContent-Disposition: attachment; filename=\"nota.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\nAAAA\r\n--out--\r\n"

	cases := []struct{ name, raw, want string }{
		{"multipart", multipartBody, "Olá, tudo bem?\n\n📎 Anexos no e-mail original: nota.pdf"},
		{"latin1", head + "Content-Type: text/plain; charset=ISO-8859-1\r\n\r\nN\xe3o recebi \x93hoje\x94", "Não recebi “hoje”"},
		{"unlabelled", head + "\r\nInforma\xe7\xe3o", "Informação"},
		{"base64", head + "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString([]byte("Ação")), "Ação"},
		{"html", head + "Content-Type: text/html; charset=utf-8\r\n\r\n<style>p{}</style><p>Bom&nbsp;dia</p><div>Jos&eacute;<br>ok</div><div class=\"gmail_quote\">Em x escreveu</div>", "Bom dia\nJosé\nok"},
		{"keeps links and prose", head + "\r\nveja <https://a.b>\r\nEm casa ele escreveu isso ontem", "veja <https://a.b>\nEm casa ele escreveu isso ontem"},
		{"nul byte", head + "\r\na\x00b", "ab"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseRawEmail(1, []byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			if got.Body != tc.want {
				t.Fatalf("body = %q, want %q", got.Body, tc.want)
			}
			if got.FromName != "João" || got.FromEmail != "joao@example.com" || got.Subject != "Orçamento" || got.MessageID != "abc@x" {
				t.Fatalf("headers = %+v", got)
			}
		})
	}

	gmail, err := parseGmailMessage("g1", "1700000000000", base64.URLEncoding.EncodeToString([]byte("From: a@b.c\r\n\r\n"+strings.Repeat("texto ", 100))))
	if err != nil || len(gmail.Body) < 500 || gmail.MessageID != "gmail:g1" || gmail.Date.IsZero() {
		t.Fatalf("gmail = %+v, %v", gmail, err)
	}
}

func TestSaveEmailNotifiesAndReopens(t *testing.T) {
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
	s := NewEmailService(db, hub, &config.Config{JWTSecret: "test"})

	company, channel := uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(`INSERT INTO companies (id, name, slug) VALUES ($1, 'T', $2)`, company, company); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO channels (id, company_id, name, type, status, is_active) VALUES ($1, $2, 'E', 'email', 'connected', true)`, channel, company); err != nil {
		t.Fatal(err)
	}
	save := func(id, body string, at time.Time) {
		t.Helper()
		if ok, err := s.saveEmail(company, channel, fetchedEmail{MessageID: id + company, FromEmail: "c@x.y", Subject: strings.Repeat("ç", 600), Body: body, Date: at}); err != nil || !ok {
			t.Fatalf("%s: ok=%v err=%v", id, ok, err)
		}
	}
	state := func() (status, preview string, unread int, total int) {
		t.Helper()
		if err := db.QueryRow(`SELECT status, last_message_preview, unread_count, (SELECT COUNT(*) FROM conversations WHERE company_id = $1) FROM conversations WHERE company_id = $1`, company).Scan(&status, &preview, &unread, &total); err != nil {
			t.Fatal(err)
		}
		return
	}

	brasilia := time.FixedZone("BRT", -3*3600)
	now := time.Now()
	save("1", strings.Repeat("a", 159)+"ção", now.In(brasilia))
	if status, preview, unread, _ := state(); status != "open" || unread != 1 || !utf8.ValidString(preview) || len(preview) != 159 {
		t.Fatalf("after first: %s %d %q", status, unread, preview)
	}
	var stored time.Time
	if err := db.QueryRow(`SELECT created_at FROM messages WHERE company_id = $1`, company).Scan(&stored); err != nil || stored.Sub(now).Abs() > time.Minute {
		t.Fatalf("created_at = %v, want about %v (%v)", stored, now.UTC(), err)
	}

	if _, err := db.Exec(`UPDATE conversations SET status = 'resolved', resolved_at = NOW(), unread_count = 0 WHERE company_id = $1`, company); err != nil {
		t.Fatal(err)
	}
	save("old", "histórico", now.Add(-48*time.Hour))
	if status, _, unread, _ := state(); status != "resolved" || unread != 0 {
		t.Fatalf("old message reopened the conversation: %s %d", status, unread)
	}
	save("2", "ainda preciso de ajuda", now.Add(time.Minute))
	if status, preview, unread, total := state(); status != "open" || unread != 1 || preview != "ainda preciso de ajuda" || total != 1 {
		t.Fatalf("reply to resolved: %s %d %q total=%d", status, unread, preview, total)
	}

	// An older message read later doesn't take over the conversation's preview.
	save("late", "antigo", now.Add(-time.Hour))
	if _, preview, unread, _ := state(); preview != "ainda preciso de ajuda" || unread != 2 {
		t.Fatalf("older message: %d %q", unread, preview)
	}

	again := func(id string) bool {
		t.Helper()
		ok, err := s.saveEmail(company, channel, fetchedEmail{MessageID: id + company, FromEmail: "c@x.y", Subject: "S", Body: "x", Date: now})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if _, err := db.Exec(`UPDATE contacts SET is_blocked = true WHERE company_id = $1`, company); err != nil {
		t.Fatal(err)
	}
	if again("blocked") {
		t.Fatal("blocked sender was accepted")
	}
	if _, err := db.Exec(`DELETE FROM contacts WHERE company_id = $1`, company); err != nil {
		t.Fatal(err)
	}
	if again("1") || again("blocked") {
		t.Fatal("an e-mail already read came back after the contact was deleted")
	}
	if !again("new") {
		t.Fatal("a new e-mail was refused")
	}
}

func TestRawEmailHeaders(t *testing.T) {
	reply := buildRawEmail("a@x.y", "b@x.y\r\nBcc: z@x.y", "Olá", "corpo", "id1@cliente")
	for _, want := range []string{"Date: ", "@x.y>\r\nIn-Reply-To: <id1@cliente>\r\nReferences: <id1@cliente>\r\nFrom: a@x.y\r\n", "\r\n\r\nY29ycG8=\r\n"} {
		if !strings.Contains(reply, want) {
			t.Fatalf("missing %q in %q", want, reply)
		}
	}
	if strings.Contains(reply, "\r\nBcc:") {
		t.Fatal("header injection")
	}
	if strings.Contains(buildRawEmail("a@x.y", "b@x.y", "S", "c", "outlook:abc"), "In-Reply-To") {
		t.Fatal("internal id used as Message-ID")
	}
}

func TestInteractiveReplyUsesChosenOption(t *testing.T) {
	message := map[string]interface{}{"interactiveResponseMessage": map[string]interface{}{
		"nativeFlowResponseMessage": map[string]interface{}{"name": "quick_reply", "paramsJson": `{"id":"2"}`},
	}}
	if got := extractInteractiveResponseContent(message); got != "2" {
		t.Fatalf("got %q, want 2", got)
	}
}
