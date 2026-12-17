package services

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evocrm/backend/internal/config"
	"github.com/evocrm/backend/internal/safe"
	ws "github.com/evocrm/backend/internal/websocket"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

type EmailService struct {
	db    *sql.DB
	wsHub *ws.Hub
	cfg   *config.Config

	// imported remembers provider ids already stored, per channel, so each
	// sync doesn't download the same Gmail messages again.
	imported sync.Map
}

// emailHTTPClient bounds Gmail/Outlook API and OAuth calls so a slow provider
// can't hold a request goroutine (or the periodic sync loop) open forever —
// http.DefaultClient/http.PostForm have no timeout by default.
var emailHTTPClient = &http.Client{Timeout: 20 * time.Second}

type EmailChannelSettings struct {
	Provider     string    `json:"provider,omitempty"`
	IMAPHost     string    `json:"imap_host"`
	IMAPPort     int       `json:"imap_port"`
	Username     string    `json:"username"`
	Password     string    `json:"password,omitempty"`
	SMTPHost     string    `json:"smtp_host,omitempty"`
	SMTPPort     int       `json:"smtp_port,omitempty"`
	SMTPUsername string    `json:"smtp_username,omitempty"`
	SMTPPassword string    `json:"smtp_password,omitempty"`
	SMTPUseTLS   bool      `json:"smtp_use_tls"`
	Mailbox      string    `json:"mailbox"`
	UseTLS       bool      `json:"use_tls"`
	LastUID      uint32    `json:"last_uid,omitempty"`
	MaxImport    int       `json:"max_import,omitempty"`
	AccessToken  string    `json:"access_token,omitempty"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenExpiry  time.Time `json:"token_expiry,omitempty"`
	EmailAddress string    `json:"email_address,omitempty"`
}

type emailSendTarget struct {
	ChannelID    string
	ChannelName  string
	ContactEmail string
	ContactName  string
	Subject      string
	// ReplyTo is the stored id of the customer's latest e-mail.
	ReplyTo     string
	Settings    EmailChannelSettings
	RawSettings  []byte
}

type fetchedEmail struct {
	UID       uint32
	MessageID string
	FromName  string
	FromEmail string
	Subject   string
	Date      time.Time
	Body      string
	// SourceID is the provider's own id, known before downloading the message.
	SourceID string
}

func NewEmailService(db *sql.DB, wsHub *ws.Hub, cfg *config.Config) *EmailService {
	return &EmailService{db: db, wsHub: wsHub, cfg: cfg}
}

func (s *EmailService) StartPeriodicSync() {
	ticker := time.NewTicker(2 * time.Minute)
	go func() {
		for range ticker.C {
			safe.Run("email-sync", s.syncActiveChannels)
		}
	}()
}

func (s *EmailService) syncActiveChannels() {
	// Includes 'error' so a channel that dropped from a transient failure
	// (network blip, IMAP timeout) self-heals on the next cycle instead of
	// staying down until someone manually reconnects it.
	rows, err := s.db.Query(`
		SELECT id, company_id
		FROM channels
		WHERE type = 'email' AND is_active = true AND status IN ('connected', 'error')
		  AND EXISTS (SELECT 1 FROM companies co WHERE co.id = channels.company_id AND co.is_active)
	`)
	if err != nil {
		log.Printf("[EMAIL] failed to list email channels: %v", err)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var channelID, companyID string
		if rows.Scan(&channelID, &companyID) == nil {
			// One mailbox with a message that breaks the reader must not stop
			// the others.
			safe.Run("email-sync-channel", func() {
				if _, err := s.SyncChannel(companyID, channelID); err != nil {
					log.Printf("[EMAIL] sync failed for channel %s: %v", channelID, err)
				}
			})
		}
	}
}

func (s *EmailService) SyncChannel(companyID, channelID string) (int, error) {
	var rawSettings []byte
	var status string
	err := s.db.QueryRow(`
		SELECT settings, status
		FROM channels
		WHERE id = $1 AND company_id = $2 AND type = 'email' AND is_active = true
	`, channelID, companyID).Scan(&rawSettings, &status)
	if err != nil {
		return 0, fmt.Errorf("email channel not found: %w", err)
	}

	settings, err := parseEmailSettings(rawSettings, s.cfg.JWTSecret)
	if err != nil {
		return 0, err
	}

	started := settings
	var emails []fetchedEmail
	var lastUID uint32
	var fetchErr error
	if settings.Provider == "gmail" || settings.Provider == "outlook" {
		emails, fetchErr = s.fetchOAuthEmails(channelID, &settings)
		lastUID = settings.LastUID
	} else {
		emails, lastUID, fetchErr = fetchInboxEmails(settings)
	}

	// Even when fetchErr is set, IMAP may have returned some emails/lastUID
	// before the failure (e.g. connection dropped mid-fetch). Save that
	// partial progress so a retry resumes instead of redoing everything.
	// Gmail and Outlook list the newest first; conversations are built in the
	// order things were written. IMAP keeps its UID order, which tracks progress.
	if settings.Provider == "gmail" || settings.Provider == "outlook" {
		sort.SliceStable(emails, func(i, j int) bool { return emails[i].Date.Before(emails[j].Date) })
	}
	imported := 0
	for _, item := range emails {
		if item.UID > 0 && item.UID <= settings.LastUID {
			continue
		}
		ok, err := s.saveEmail(companyID, channelID, item)
		if err != nil {
			log.Printf("[EMAIL] failed to save uid %d from channel %s: %v", item.UID, channelID, err)
			// Try it again on the next sync instead of moving past it, unless
			// the content itself is what the database refuses.
			var dbErr *pq.Error
			permanent := errors.As(err, &dbErr) && dbErr.Code.Class() == "22"
			if !permanent && item.UID > 0 && item.UID-1 < lastUID {
				lastUID = item.UID - 1
			}
			continue
		}
		if item.SourceID != "" {
			s.imported.Store(channelID+"|"+item.SourceID, struct{}{})
		}
		if ok {
			imported++
		}
	}

	newStatus := "connected"
	if fetchErr != nil {
		newStatus = "error"
	}
	s.saveProgress(companyID, channelID, started, settings, lastUID, newStatus)

	if fetchErr != nil {
		return imported, fetchErr
	}
	return imported, nil
}

func (s *EmailService) SendReply(companyID, conversationID, content string) (string, error) {
	target, err := s.getEmailSendTarget(companyID, conversationID)
	if err != nil {
		return "", err
	}
	if target.ContactEmail == "" {
		return "", fmt.Errorf("contato sem e-mail")
	}

	subject := strings.TrimSpace(target.Subject)
	if subject == "" {
		subject = "Resposta"
	}
	if !strings.HasPrefix(strings.ToLower(subject), "re:") {
		subject = "Re: " + subject
	}

	var externalID string
	before := target.Settings
	switch target.Settings.Provider {
	case "gmail":
		externalID, err = s.sendGmailReply(&target.Settings, target.ContactEmail, subject, content, target.ReplyTo)
	case "outlook":
		externalID, err = s.sendOutlookReply(&target.Settings, target.ContactEmail, subject, content, target.ReplyTo)
	default:
		externalID, err = sendSMTPReply(target.Settings, target.ContactEmail, subject, content, target.ReplyTo)
	}
	s.saveRefreshedToken(companyID, target.ChannelID, before, target.Settings)
	if err != nil {
		return "", err
	}
	return externalID, nil
}

// saveProgress stores only what a sync or a send found out: the last e-mail
// read and the renewed token. The channel is read again, because someone may
// have saved new settings meanwhile; what belongs to another account is dropped.
func (s *EmailService) saveProgress(companyID, channelID string, before, after EmailChannelSettings, lastUID uint32, status string) {
	err := func() error {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var raw []byte
		if err := tx.QueryRow("SELECT settings FROM channels WHERE id = $1 AND company_id = $2 FOR UPDATE", channelID, companyID).Scan(&raw); err != nil {
			return err
		}
		current, err := parseEmailSettings(raw, s.cfg.JWTSecret)
		if err != nil {
			return err
		}
		if !sameMailbox(current, before) {
			return nil
		}
		if lastUID > current.LastUID {
			current.LastUID = lastUID
		}
		if after.AccessToken != before.AccessToken && current.RefreshToken == before.RefreshToken {
			current.AccessToken, current.RefreshToken, current.TokenExpiry = after.AccessToken, after.RefreshToken, after.TokenExpiry
		}
		if current.Password != before.Password {
			status = "" // the result says nothing about the new password
		}
		updated, err := MarshalEmailSettings(current, s.cfg.JWTSecret)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`
			UPDATE channels SET settings = $1, status = COALESCE(NULLIF($2, ''), status), updated_at = NOW()
			WHERE id = $3 AND company_id = $4
		`, updated, status, channelID, companyID); err != nil {
			return err
		}
		return tx.Commit()
	}()
	if err != nil {
		log.Printf("[EMAIL] failed to save the progress of channel %s: %v", channelID, err)
	}
}

func sameMailbox(a, b EmailChannelSettings) bool {
	return a.Provider == b.Provider && a.IMAPHost == b.IMAPHost && a.Username == b.Username && a.Mailbox == b.Mailbox
}

// saveRefreshedToken stores a renewed OAuth token even when the send that
// renewed it failed: the provider may already have dropped the old one.
func (s *EmailService) saveRefreshedToken(companyID, channelID string, before, after EmailChannelSettings) {
	if after.AccessToken != before.AccessToken {
		s.saveProgress(companyID, channelID, before, after, 0, "")
	}
}

func (s *EmailService) SendMarketingEmail(companyID, channelID, to, subject, content string) (string, error) {
	channelID = strings.TrimSpace(channelID)
	to = strings.TrimSpace(to)
	subject = strings.TrimSpace(subject)
	content = strings.TrimSpace(content)
	if channelID == "" {
		return "", fmt.Errorf("selecione uma caixa de entrada de e-mail")
	}
	if to == "" {
		return "", fmt.Errorf("destinatário sem e-mail")
	}
	if subject == "" {
		return "", fmt.Errorf("assunto do e-mail é obrigatório")
	}
	if content == "" {
		return "", fmt.Errorf("mensagem do e-mail é obrigatória")
	}

	var rawSettings []byte
	var status string
	err := s.db.QueryRow(`
		SELECT settings, COALESCE(status, 'disconnected')
		FROM channels
		WHERE id = $1 AND company_id = $2 AND type = 'email' AND COALESCE(is_active, true) = true
	`, channelID, companyID).Scan(&rawSettings, &status)
	if err != nil {
		return "", fmt.Errorf("caixa de entrada de e-mail não encontrada")
	}
	// 'error' is a sync that failed and will be tried again; sending may work.
	if status != "connected" && status != "error" {
		return "", fmt.Errorf("caixa de entrada de e-mail não conectada")
	}

	settings, err := parseEmailSettings(rawSettings, s.cfg.JWTSecret)
	if err != nil {
		return "", err
	}

	var externalID string
	before := settings
	switch settings.Provider {
	case "gmail":
		externalID, err = s.sendGmailReply(&settings, to, subject, content, "")
	case "outlook":
		externalID, err = s.sendOutlookReply(&settings, to, subject, content, "")
	default:
		externalID, err = sendSMTPReply(settings, to, subject, content, "")
	}
	s.saveRefreshedToken(companyID, channelID, before, settings)
	if err != nil {
		return "", err
	}
	return externalID, nil
}

func (s *EmailService) getEmailSendTarget(companyID, conversationID string) (emailSendTarget, error) {
	var target emailSendTarget
	err := s.db.QueryRow(`
		SELECT ch.id, ch.name, ch.settings, COALESCE(co.email, ''), COALESCE(co.name, ''), COALESCE(c.subject, ''),
		       COALESCE((SELECT m.external_id FROM messages m
		                 WHERE m.conversation_id = c.id AND m.sender_type = 'contact' AND m.message_type = 'email'
		                 ORDER BY m.created_at DESC LIMIT 1), '')
		FROM conversations c
		JOIN channels ch ON c.channel_id = ch.id
		JOIN contacts co ON c.contact_id = co.id
		WHERE c.id = $1 AND c.company_id = $2 AND ch.type = 'email'
	`, conversationID, companyID).Scan(&target.ChannelID, &target.ChannelName, &target.RawSettings, &target.ContactEmail, &target.ContactName, &target.Subject, &target.ReplyTo)
	if err != nil {
		return target, fmt.Errorf("conversa de e-mail não encontrada: %w", err)
	}
	settings, err := parseEmailSettings(target.RawSettings, s.cfg.JWTSecret)
	if err != nil {
		return target, err
	}
	target.Settings = settings
	return target, nil
}

func (s *EmailService) sendGmailReply(settings *EmailChannelSettings, to, subject, body, replyTo string) (string, error) {
	if err := s.ensureOAuthAccess(settings); err != nil {
		return "", err
	}
	from := settings.EmailAddress
	if from == "" {
		from = settings.Username
	}
	rawMessage := buildRawEmail(from, to, subject, body, replyTo)
	payload, _ := json.Marshal(map[string]string{
		"raw": base64.RawURLEncoding.EncodeToString([]byte(rawMessage)),
	})
	req, _ := http.NewRequest("POST", "https://gmail.googleapis.com/gmail/v1/users/me/messages/send", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+settings.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := emailHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("Gmail API falhou ao enviar: %s", string(respBody))
	}
	var raw struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&raw)
	if raw.ID != "" {
		return "gmail:" + raw.ID, nil
	}
	return "gmail:sent:" + uuid.New().String(), nil
}

func (s *EmailService) sendOutlookReply(settings *EmailChannelSettings, to, subject, body, replyTo string) (string, error) {
	if err := s.ensureOAuthAccess(settings); err != nil {
		return "", err
	}
	if id := strings.TrimPrefix(replyTo, "outlook:"); id != replyTo && id != "" {
		// Answering the original keeps both sides in the same thread. It only
		// falls through when the original is gone, so nothing is sent twice.
		sent, err := sendOutlookThreadReply(settings.AccessToken, id, to, body)
		if err != nil {
			return "", err
		}
		if sent {
			return "outlook:sent:" + uuid.New().String(), nil
		}
	}
	payload, _ := json.Marshal(map[string]interface{}{
		"message": map[string]interface{}{
			"subject": subject,
			"body": map[string]string{
				"contentType": "Text",
				"content":     body,
			},
			"toRecipients": []map[string]interface{}{
				{"emailAddress": map[string]string{"address": to}},
			},
		},
		"saveToSentItems": true,
	})
	req, _ := http.NewRequest("POST", "https://graph.microsoft.com/v1.0/me/sendMail", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+settings.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := emailHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("Microsoft Graph falhou ao enviar: %s", string(respBody))
	}
	return "outlook:sent:" + uuid.New().String(), nil
}

// sendOutlookThreadReply reports false when the original no longer exists.
func sendOutlookThreadReply(accessToken, messageID, to, body string) (bool, error) {
	payload, _ := json.Marshal(map[string]interface{}{
		"message": map[string]interface{}{
			"body":         map[string]string{"contentType": "Text", "content": body},
			"toRecipients": []map[string]interface{}{{"emailAddress": map[string]string{"address": to}}},
		},
	})
	req, _ := http.NewRequest("POST", "https://graph.microsoft.com/v1.0/me/messages/"+url.PathEscape(messageID)+"/reply", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := emailHTTPClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadRequest {
		return false, nil
	}
	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return false, fmt.Errorf("Microsoft Graph falhou ao responder: %s", string(respBody))
	}
	return true, nil
}

func (s *EmailService) ensureOAuthAccess(settings *EmailChannelSettings) error {
	if settings.AccessToken == "" {
		return fmt.Errorf("conta OAuth sem token de acesso")
	}
	if !settings.TokenExpiry.IsZero() && time.Now().After(settings.TokenExpiry.Add(-2*time.Minute)) {
		return s.refreshOAuthToken(settings)
	}
	return nil
}

func sendSMTPReply(settings EmailChannelSettings, to, subject, body, replyTo string) (string, error) {
	host := strings.TrimSpace(settings.SMTPHost)
	if host == "" {
		return "", fmt.Errorf("SMTP não configurado para este canal")
	}
	port := settings.SMTPPort
	if port == 0 {
		if settings.SMTPUseTLS {
			port = 465
		} else {
			port = 587
		}
	}
	username := settings.SMTPUsername
	if username == "" {
		username = settings.Username
	}
	password := settings.SMTPPassword
	if password == "" {
		password = settings.Password
	}
	from := settings.EmailAddress
	if from == "" {
		from = username
	}
	if username == "" || password == "" || from == "" {
		return "", fmt.Errorf("usuário, senha ou remetente SMTP ausente")
	}

	address := fmt.Sprintf("%s:%d", host, port)
	message := []byte(buildRawEmail(from, to, subject, body, replyTo))
	auth := smtp.PlainAuth("", username, password, host)

	if err := deliverSMTP(address, host, auth, from, to, message, settings.SMTPUseTLS && port == 465); err != nil {
		return "", err
	}
	return "smtp:sent:" + uuid.New().String(), nil
}

// deliverSMTP is smtp.SendMail with a time limit: a server that accepted the
// connection and went quiet used to hold the attendant's screen and, in a
// campaign, every e-mail after that one.
func deliverSMTP(address, host string, auth smtp.Auth, from, to string, message []byte, implicitTLS bool) error {
	conn, err := net.DialTimeout("tcp", address, smtpTimeout/3)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(smtpTimeout)); err != nil {
		return err
	}
	tlsConfig := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if implicitTLS {
		conn = tls.Client(conn, tlsConfig)
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer client.Close()
	if !implicitTLS {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsConfig); err != nil {
				return err
			}
		}
	}
	if err := client.Auth(auth); err != nil {
		return err
	}
	if err := client.Mail(from); err != nil {
		return err
	}
	if err := client.Rcpt(to); err != nil {
		return err
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := writer.Write(message); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	_ = client.Quit() // already accepted
	return nil
}

var smtpTimeout = time.Minute

// encodeEmailBody writes the text in base64. Plain 8-bit text breaks on servers
// that refuse accents or lines over 998 bytes, and one paragraph is one line.
func encodeEmailBody(body string) string {
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")
	encoded := base64.StdEncoding.EncodeToString([]byte(body))
	var lines strings.Builder
	for len(encoded) > 76 {
		lines.WriteString(encoded[:76] + "\r\n")
		encoded = encoded[76:]
	}
	return lines.String() + encoded + "\r\n"
}

var emailHeaderBreaks = strings.NewReplacer("\r", "", "\n", "")

// buildRawEmail writes the headers servers expect from a legitimate sender.
// replyTo links the answer to the customer's message, otherwise it shows up as
// a new conversation; ids made up here (no "@") are not Message-IDs.
func buildRawEmail(from, to, subject, body, replyTo string) string {
	from, to = emailHeaderBreaks.Replace(from), emailHeaderBreaks.Replace(to)
	encodedSubject := mime.QEncoding.Encode("utf-8", subject)
	domain := "localhost"
	if at := strings.LastIndex(from, "@"); at >= 0 && at+1 < len(from) {
		domain = strings.Trim(from[at+1:], "> ")
	}
	thread := ""
	if replyTo = emailHeaderBreaks.Replace(replyTo); strings.Contains(replyTo, "@") && !strings.ContainsAny(replyTo, "<> ") {
		thread = fmt.Sprintf("In-Reply-To: <%s>\r\nReferences: <%s>\r\n", replyTo, replyTo)
	}
	return fmt.Sprintf("Date: %s\r\nMessage-ID: <%s@%s>\r\n%s", time.Now().Format(time.RFC1123Z), uuid.New().String(), domain, thread) +
		fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n%s", from, to, encodedSubject, encodeEmailBody(body))
}

func (s *EmailService) fetchOAuthEmails(channelID string, settings *EmailChannelSettings) ([]fetchedEmail, error) {
	if settings.AccessToken == "" {
		return nil, fmt.Errorf("conta OAuth sem token de acesso")
	}
	if !settings.TokenExpiry.IsZero() && time.Now().After(settings.TokenExpiry.Add(-2*time.Minute)) {
		if err := s.refreshOAuthToken(settings); err != nil {
			return nil, err
		}
	}
	if settings.Provider == "gmail" {
		return fetchGmailAPIEmails(settings, func(id string) bool {
			_, known := s.imported.Load(channelID + "|gmail:" + id)
			return known
		})
	}
	if settings.Provider == "outlook" {
		return fetchOutlookAPIEmails(settings)
	}
	return nil, fmt.Errorf("provedor OAuth não suportado")
}

func (s *EmailService) refreshOAuthToken(settings *EmailChannelSettings) error {
	if settings.RefreshToken == "" {
		return fmt.Errorf("refresh token ausente")
	}

	values := url.Values{}
	values.Set("grant_type", "refresh_token")
	values.Set("refresh_token", settings.RefreshToken)

	tokenURL := ""
	if settings.Provider == "gmail" {
		tokenURL = "https://oauth2.googleapis.com/token"
		values.Set("client_id", s.cfg.GoogleClientID)
		values.Set("client_secret", s.cfg.GoogleClientSecret)
	} else if settings.Provider == "outlook" {
		tokenURL = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
		values.Set("client_id", s.cfg.MicrosoftClientID)
		values.Set("client_secret", s.cfg.MicrosoftClientSecret)
	}
	if tokenURL == "" {
		return fmt.Errorf("provedor inválido")
	}

	resp, err := emailHTTPClient.PostForm(tokenURL, values)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("falha ao renovar token: %s", string(body))
	}

	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&token); err != nil {
		return err
	}
	if token.AccessToken != "" {
		settings.AccessToken = token.AccessToken
	}
	if token.RefreshToken != "" {
		settings.RefreshToken = token.RefreshToken
	}
	if token.ExpiresIn > 0 {
		settings.TokenExpiry = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second)
	}
	return nil
}

func fetchGmailAPIEmails(settings *EmailChannelSettings, known func(id string) bool) ([]fetchedEmail, error) {
	maxResults := settings.MaxImport
	if maxResults <= 0 || maxResults > 100 {
		maxResults = 50
	}
	endpoint := fmt.Sprintf("https://gmail.googleapis.com/gmail/v1/users/me/messages?maxResults=%d&q=in:inbox", maxResults)
	req, _ := http.NewRequest("GET", endpoint, nil)
	req.Header.Set("Authorization", "Bearer "+settings.AccessToken)
	resp, err := emailHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("Gmail API retornou erro: %s", string(body))
	}

	var list struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, err
	}

	var result []fetchedEmail
	for _, item := range list.Messages {
		if known(item.ID) {
			continue
		}
		msg, err := fetchGmailMessage(settings.AccessToken, item.ID)
		if err == nil && msg.FromEmail != "" {
			result = append(result, msg)
		}
	}
	return result, nil
}

func fetchGmailMessage(accessToken, id string) (fetchedEmail, error) {
	// "raw" is the complete original message. The snippet used before is only
	// a ~200 character preview, so longer e-mails arrived cut off.
	req, _ := http.NewRequest("GET", "https://gmail.googleapis.com/gmail/v1/users/me/messages/"+url.PathEscape(id)+"?format=raw", nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := emailHTTPClient.Do(req)
	if err != nil {
		return fetchedEmail{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fetchedEmail{}, fmt.Errorf("falha ao ler mensagem Gmail")
	}
	var raw struct {
		ID           string `json:"id"`
		InternalDate string `json:"internalDate"`
		Raw          string `json:"raw"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return fetchedEmail{}, err
	}
	return parseGmailMessage(raw.ID, raw.InternalDate, raw.Raw)
}

func parseGmailMessage(id, internalDate, encoded string) (fetchedEmail, error) {
	source, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(encoded, "="))
	if err != nil {
		return fetchedEmail{}, fmt.Errorf("mensagem Gmail inválida: %w", err)
	}
	msg, err := parseRawEmail(0, source)
	if err != nil {
		return fetchedEmail{}, err
	}
	msg.SourceID = "gmail:" + id
	if msg.MessageID == "" {
		msg.MessageID = msg.SourceID
	}
	if msg.Date.IsZero() && internalDate != "" {
		if ms, err := strconv.ParseInt(internalDate, 10, 64); err == nil {
			msg.Date = time.UnixMilli(ms)
		}
	}
	return msg, nil
}

func fetchOutlookAPIEmails(settings *EmailChannelSettings) ([]fetchedEmail, error) {
	top := settings.MaxImport
	if top <= 0 || top > 100 {
		top = 50
	}
	// Only the inbox: /me/messages spans every folder, so replies sent from
	// here came back in as if the customer had written them.
	endpoint := fmt.Sprintf("https://graph.microsoft.com/v1.0/me/mailFolders/inbox/messages?$top=%d&$orderby=receivedDateTime%%20desc&$select=id,subject,from,receivedDateTime,body", top)
	req, _ := http.NewRequest("GET", endpoint, nil)
	req.Header.Set("Authorization", "Bearer "+settings.AccessToken)
	resp, err := emailHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("Microsoft Graph retornou erro: %s", string(body))
	}

	var raw struct {
		Value []struct {
			ID               string `json:"id"`
			Subject          string `json:"subject"`
			ReceivedDateTime string `json:"receivedDateTime"`
			Body             struct {
				ContentType string `json:"contentType"`
				Content     string `json:"content"`
			} `json:"body"`
			From             struct {
				EmailAddress struct {
					Name    string `json:"name"`
					Address string `json:"address"`
				} `json:"emailAddress"`
			} `json:"from"`
		} `json:"value"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	var result []fetchedEmail
	for _, item := range raw.Value {
		date, _ := time.Parse(time.RFC3339, item.ReceivedDateTime)
		body := item.Body.Content
		if strings.EqualFold(item.Body.ContentType, "html") {
			body = htmlToText(body)
		}
		result = append(result, fetchedEmail{
			MessageID: "outlook:" + item.ID,
			FromName:  item.From.EmailAddress.Name,
			FromEmail: strings.ToLower(item.From.EmailAddress.Address),
			Subject:   item.Subject,
			Date:      date,
			Body:      cleanEmailBody(cleanDatabaseText(body)),
		})
	}
	return result, nil
}

func (s *EmailService) saveEmail(companyID, channelID string, item fetchedEmail) (bool, error) {
	externalID := item.MessageID
	if externalID == "" {
		externalID = fmt.Sprintf("imap:%s:%d", channelID, item.UID)
	}
	// Column limits; overflowing one rejected the whole e-mail.
	if len(externalID) > 255 {
		sum := sha256.Sum256([]byte(externalID))
		externalID = "email-id:" + hex.EncodeToString(sum[:])
	}
	item.Subject = truncateRunes(item.Subject, 500)
	item.FromName = truncateRunes(item.FromName, 250)

	var exists bool
	// imported_emails outlives the message, so a deleted contact or message
	// doesn't come back when the mailbox is read again.
	if err := s.db.QueryRow(`
		SELECT EXISTS(SELECT 1 FROM messages WHERE company_id = $1 AND external_id = $2)
		    OR EXISTS(SELECT 1 FROM imported_emails WHERE channel_id = $3 AND external_id = $2)
	`, companyID, externalID, channelID).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	remember := func() error {
		_, err := s.db.Exec(`INSERT INTO imported_emails (channel_id, external_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, channelID, externalID)
		return err
	}

	contactID, err := s.getOrCreateEmailContact(companyID, item.FromName, item.FromEmail)
	if err != nil {
		return false, err
	}

	var blocked bool
	if err := s.db.QueryRow("SELECT COALESCE(is_blocked, false) FROM contacts WHERE id = $1 AND company_id = $2", contactID, companyID).Scan(&blocked); err != nil {
		return false, err
	}
	if blocked {
		return false, remember()
	}

	conversationID, isNew, isResolved, err := s.getOrCreateEmailConversation(companyID, contactID, channelID, item.Subject)
	if err != nil {
		return false, err
	}

	msgID := uuid.New().String()
	content := strings.TrimSpace(item.Body)
	if content == "" {
		content = "(email sem texto)"
	}
	metadata, _ := json.Marshal(map[string]interface{}{
		"email_uid":     item.UID,
		"email_subject": item.Subject,
		"email_from":    item.FromEmail,
	})

	createdAt := item.Date
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	// The columns have no time zone: without this the sender's local hour was
	// stored as if it were UTC.
	createdAt = createdAt.UTC()

	_, err = s.db.Exec(`
		INSERT INTO messages (id, conversation_id, company_id, sender_type, sender_id, content, message_type, external_id, status, metadata, created_at)
		VALUES ($1, $2, $3, 'contact', $4, $5, 'email', $6, 'delivered', $7, $8)
	`, msgID, conversationID, companyID, contactID, content, externalID, metadata, createdAt)
	if err != nil {
		return false, err
	}

	if err := remember(); err != nil {
		log.Printf("[EMAIL] failed to remember message %s of channel %s: %v", externalID, channelID, err)
	}

	preview := truncatePreview(content, 160)
	reopened := false
	if isResolved {
		// A reply to a resolved conversation is new work. Older messages (a
		// first import of the mailbox) only complete the history; the margin
		// covers one that arrived while the conversation was being closed.
		result, reopenErr := s.db.Exec(`
			UPDATE conversations
			SET status = 'open', resolved_at = NULL,
			    last_message_preview = CASE WHEN last_message_at > $1 THEN last_message_preview ELSE $2 END,
			    last_message_at = GREATEST(COALESCE(last_message_at, $1), $1),
			    unread_count = COALESCE(unread_count, 0) + 1, updated_at = NOW()
			WHERE id = $3 AND company_id = $4
			  AND (resolved_at IS NULL OR resolved_at < $1::timestamp + INTERVAL '15 minutes')
		`, createdAt, preview, conversationID, companyID)
		if reopenErr != nil {
			return false, reopenErr
		}
		affected, _ := result.RowsAffected()
		reopened = affected > 0
	}
	if reopened {
		publishConversationState(s.db, s.wsHub, companyID, conversationID)
	} else if isResolved {
		_, err = s.db.Exec(`
			UPDATE conversations
			SET last_message_at = GREATEST(COALESCE(last_message_at, $1), $1),
			    last_message_preview = CASE WHEN last_message_at > $1 THEN last_message_preview ELSE $2 END,
			    subject = COALESCE(NULLIF(subject, ''), $3),
			    updated_at = NOW()
			WHERE id = $4 AND company_id = $5
		`, createdAt, preview, item.Subject, conversationID, companyID)
	} else {
		_, err = s.db.Exec(`
			UPDATE conversations
			SET last_message_at = CASE WHEN $6 THEN $1 ELSE GREATEST(COALESCE(last_message_at, $1), $1) END,
			    last_message_preview = CASE WHEN NOT $6 AND last_message_at > $1 THEN last_message_preview ELSE $2 END,
			    unread_count = COALESCE(unread_count, 0) + 1, subject = COALESCE(NULLIF(subject, ''), $3), updated_at = NOW()
			WHERE id = $4 AND company_id = $5
		`, createdAt, preview, item.Subject, conversationID, companyID, isNew)
	}
	if err != nil {
		return false, err
	}

	if isResolved && !reopened {
		return true, nil
	}

	messagePayload := map[string]interface{}{
		"id":              msgID,
		"conversation_id": conversationID,
		"company_id":      companyID,
		"sender_type":     "contact",
		"sender_id":       contactID,
		"content":         content,
		"message_type":    "email",
		"external_id":     externalID,
		"status":          "delivered",
		"created_at":      createdAt,
	}
	s.wsHub.BroadcastToCompany(companyID, ws.EventNewMessage, messagePayload)
	if isNew {
		s.wsHub.BroadcastToCompany(companyID, ws.EventConversationNew, map[string]interface{}{"id": conversationID})
	}

	return true, nil
}

func (s *EmailService) getOrCreateEmailContact(companyID, name, email string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		email = "sem-email-" + uuid.New().String() + "@local"
	}

	var contactID string
	err := s.db.QueryRow("SELECT id FROM contacts WHERE company_id = $1 AND lower(email) = $2 ORDER BY created_at DESC LIMIT 1", companyID, email).Scan(&contactID)
	if err == nil {
		return contactID, nil
	}

	if strings.TrimSpace(name) == "" {
		name = email
	}
	contactID = uuid.New().String()
	_, err = s.db.Exec(`
		INSERT INTO contacts (id, company_id, name, email, origin)
		VALUES ($1, $2, $3, $4, 'email')
	`, contactID, companyID, name, email)
	return contactID, err
}

func (s *EmailService) getOrCreateEmailConversation(companyID, contactID, channelID, subject string) (string, bool, bool, error) {
	var conversationID string
	err := s.db.QueryRow(`
		SELECT id
		FROM conversations
		WHERE company_id = $1 AND contact_id = $2 AND channel_id = $3 AND status != 'resolved'
		ORDER BY created_at DESC
		LIMIT 1
	`, companyID, contactID, channelID).Scan(&conversationID)
	if err == nil {
		return conversationID, false, false, nil
	}

	normalizedSubject := normalizeEmailSubject(subject)
	if normalizedSubject != "" {
		err = s.db.QueryRow(`
			SELECT id
			FROM conversations
			WHERE company_id = $1
			  AND contact_id = $2
			  AND channel_id = $3
			  AND status = 'resolved'
			  AND lower(regexp_replace(regexp_replace(COALESCE(subject, ''), '^\s*(re|fw|fwd)\s*:\s*', '', 'i'), '\s+', ' ', 'g')) = $4
			ORDER BY resolved_at DESC NULLS LAST, updated_at DESC
			LIMIT 1
		`, companyID, contactID, channelID, normalizedSubject).Scan(&conversationID)
		if err == nil {
			return conversationID, false, true, nil
		}
	}

	conversationID = uuid.New().String()
	_, err = s.db.Exec(`
		INSERT INTO conversations (id, company_id, contact_id, channel_id, status, subject, last_message_at)
		VALUES ($1, $2, $3, $4, 'open', $5, NOW())
	`, conversationID, companyID, contactID, channelID, subject)
	if err == nil {
		ApplyConversationSLA(s.db, companyID, conversationID)
	}
	return conversationID, true, false, err
}

func normalizeEmailSubject(subject string) string {
	value := strings.ToLower(strings.TrimSpace(subject))
	for {
		next := regexp.MustCompile(`^\s*(re|fw|fwd)\s*:\s*`).ReplaceAllString(value, "")
		next = strings.TrimSpace(next)
		if next == value {
			break
		}
		value = next
	}
	value = regexp.MustCompile(`\s+`).ReplaceAllString(value, " ")
	return value
}

// Email channel credentials live inside the channels.settings JSON blob.
// They used to be stored in the clear, so anyone with read access to the
// database — a backup, a dump, a stray query — got working mailbox logins
// and OAuth tokens. These are encrypted with the same scheme as the TOTP
// secrets, which leaves existing plaintext rows readable (DecryptSecret
// passes through anything unprefixed) and re-writes them encrypted on the
// next save.
func encryptEmailSecrets(settings *EmailChannelSettings, seed string) {
	for _, field := range []*string{&settings.Password, &settings.SMTPPassword, &settings.AccessToken, &settings.RefreshToken} {
		// Keep the original value if encryption fails, so a bad seed can
		// never silently wipe a working credential.
		if encrypted, err := EncryptSecret(*field, seed); err == nil {
			*field = encrypted
		}
	}
}

func decryptEmailSecrets(settings *EmailChannelSettings, seed string) {
	settings.Password = DecryptSecret(settings.Password, seed)
	settings.SMTPPassword = DecryptSecret(settings.SMTPPassword, seed)
	settings.AccessToken = DecryptSecret(settings.AccessToken, seed)
	settings.RefreshToken = DecryptSecret(settings.RefreshToken, seed)
}

// MarshalEmailSettings serializes channel settings for storage with the
// credentials encrypted. Every write path goes through this instead of
// json.Marshal so a new one can't quietly reintroduce plaintext secrets.
func MarshalEmailSettings(settings EmailChannelSettings, seed string) ([]byte, error) {
	encryptEmailSecrets(&settings, seed)
	return json.Marshal(settings)
}

func parseEmailSettings(raw []byte, seed string) (EmailChannelSettings, error) {
	var settings EmailChannelSettings
	if err := json.Unmarshal(raw, &settings); err != nil {
		return settings, fmt.Errorf("invalid email settings: %w", err)
	}
	decryptEmailSecrets(&settings, seed)
	if settings.Provider == "gmail" || settings.Provider == "outlook" {
		if settings.AccessToken == "" && settings.RefreshToken == "" {
			return settings, fmt.Errorf("conta OAuth sem tokens")
		}
		if settings.MaxImport <= 0 {
			settings.MaxImport = 100
		}
		return settings, nil
	}
	if settings.IMAPHost == "" || settings.Username == "" || settings.Password == "" {
		return settings, fmt.Errorf("IMAP host, user and password are required")
	}
	if settings.IMAPPort == 0 {
		if settings.UseTLS {
			settings.IMAPPort = 993
		} else {
			settings.IMAPPort = 143
		}
	}
	if settings.Mailbox == "" {
		settings.Mailbox = "INBOX"
	}
	if settings.MaxImport <= 0 {
		settings.MaxImport = 500
	}
	return settings, nil
}

func ParseEmailSettingsForHandler(raw []byte, seed string) (EmailChannelSettings, error) {
	return parseEmailSettings(raw, seed)
}

func fetchInboxEmails(settings EmailChannelSettings) ([]fetchedEmail, uint32, error) {
	conn, reader, err := dialIMAP(settings)
	if err != nil {
		return nil, settings.LastUID, err
	}
	defer conn.Close()

	// Without a deadline, a server that stops responding mid-session leaves
	// this blocked on ReadString forever — since periodic sync runs all
	// channels sequentially in one goroutine, that hangs every future sync.
	if err := conn.SetDeadline(time.Now().Add(90 * time.Second)); err != nil {
		return nil, settings.LastUID, err
	}

	if _, err := readIMAPUntil(reader, ""); err != nil {
		return nil, settings.LastUID, err
	}

	if err := sendIMAP(conn, reader, "a001", "LOGIN %s %s", imapQuote(settings.Username), imapQuote(settings.Password)); err != nil {
		return nil, settings.LastUID, err
	}
	if err := sendIMAP(conn, reader, "a002", "SELECT %s", imapQuote(settings.Mailbox)); err != nil {
		return nil, settings.LastUID, err
	}

	searchQuery := "ALL"
	if settings.LastUID > 0 {
		searchQuery = fmt.Sprintf("UID %d:*", settings.LastUID+1)
	}
	if _, err := fmt.Fprintf(conn, "a003 UID SEARCH %s\r\n", searchQuery); err != nil {
		return nil, settings.LastUID, err
	}
	lines, err := readIMAPUntil(reader, "a003")
	if err != nil {
		return nil, settings.LastUID, err
	}

	uids := parseSearchUIDs(lines)
	if len(uids) == 0 {
		_ = sendIMAP(conn, reader, "a999", "LOGOUT")
		return nil, settings.LastUID, nil
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	if settings.MaxImport > 0 && len(uids) > settings.MaxImport {
		if settings.LastUID == 0 {
			// First import of a mailbox: only the most recent ones.
			uids = uids[len(uids)-settings.MaxImport:]
		} else {
			// Oldest first; the next sync goes on from where this one stops.
			uids = uids[:settings.MaxImport]
		}
	}

	var emails []fetchedEmail
	lastUID := settings.LastUID
	for idx, uid := range uids {
		tag := fmt.Sprintf("a%03d", idx+4)
		if _, err := fmt.Fprintf(conn, "%s UID FETCH %d (BODY.PEEK[])\r\n", tag, uid); err != nil {
			return emails, lastUID, err
		}
		_, literals, err := readIMAPResponseWithLiterals(reader, tag)
		if err != nil {
			return emails, lastUID, err
		}
		if uid > lastUID {
			lastUID = uid
		}
		if len(literals) == 0 {
			continue
		}
		msg, err := parseRawEmail(uid, literals[0])
		if err == nil && msg.FromEmail != "" {
			emails = append(emails, msg)
		}
	}

	_ = sendIMAP(conn, reader, "a999", "LOGOUT")
	return emails, lastUID, nil
}

func dialIMAP(settings EmailChannelSettings) (net.Conn, *bufio.Reader, error) {
	address := fmt.Sprintf("%s:%d", settings.IMAPHost, settings.IMAPPort)
	var conn net.Conn
	var err error
	if settings.UseTLS {
		conn, err = tls.DialWithDialer(&net.Dialer{Timeout: 20 * time.Second}, "tcp", address, &tls.Config{ServerName: settings.IMAPHost, MinVersion: tls.VersionTLS12})
	} else {
		conn, err = net.DialTimeout("tcp", address, 20*time.Second)
	}
	if err != nil {
		return nil, nil, err
	}
	return conn, bufio.NewReader(conn), nil
}

func sendIMAP(conn net.Conn, reader *bufio.Reader, tag, format string, args ...interface{}) error {
	if _, err := fmt.Fprintf(conn, "%s %s\r\n", tag, fmt.Sprintf(format, args...)); err != nil {
		return err
	}
	lines, err := readIMAPUntil(reader, tag)
	if err != nil {
		return err
	}
	last := ""
	if len(lines) > 0 {
		last = lines[len(lines)-1]
	}
	if !strings.HasPrefix(strings.ToUpper(last), strings.ToUpper(tag)+" OK") {
		return fmt.Errorf("IMAP command failed: %s", last)
	}
	return nil
}

func readIMAPUntil(reader *bufio.Reader, tag string) ([]string, error) {
	lines, _, err := readIMAPResponseWithLiterals(reader, tag)
	return lines, err
}

const maxIMAPLiteral = 30 * 1024 * 1024

func readIMAPResponseWithLiterals(reader *bufio.Reader, tag string) ([]string, [][]byte, error) {
	var lines []string
	var literals [][]byte
	literalPattern := regexp.MustCompile(`\{(\d+)\}$`)

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return lines, literals, err
		}
		line = strings.TrimRight(line, "\r\n")
		lines = append(lines, line)

		if matches := literalPattern.FindStringSubmatch(line); len(matches) == 2 {
			size, _ := strconv.Atoi(matches[1])
			if size > 0 {
				// The size comes from the server: keep the beginning, where the
				// text is, and throw the rest away.
				buf := make([]byte, min(size, maxIMAPLiteral))
				if _, err := io.ReadFull(reader, buf); err != nil {
					return lines, literals, err
				}
				if _, err := io.CopyN(io.Discard, reader, int64(size-len(buf))); err != nil {
					return lines, literals, err
				}
				literals = append(literals, buf)
				_, _ = reader.ReadString('\n')
			}
		}

		if tag == "" {
			if strings.HasPrefix(line, "* OK") || strings.HasPrefix(line, "* PREAUTH") {
				return lines, literals, nil
			}
		} else if strings.HasPrefix(line, tag+" ") {
			return lines, literals, nil
		}
	}
}

func parseSearchUIDs(lines []string) []uint32 {
	var uids []uint32
	for _, line := range lines {
		upper := strings.ToUpper(line)
		if !strings.HasPrefix(upper, "* SEARCH") {
			continue
		}
		parts := strings.Fields(line)
		for _, part := range parts[2:] {
			value, err := strconv.ParseUint(part, 10, 32)
			if err == nil {
				uids = append(uids, uint32(value))
			}
		}
	}
	return uids
}

func imapQuote(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return `"` + value + `"`
}
