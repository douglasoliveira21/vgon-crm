package services

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// maxEmailBytes bounds how much of one message is parsed; text parts come
// first in practice, so a huge attachment past this point loses nothing.
const maxEmailBytes = 15 * 1024 * 1024

const maxEmailTextBytes = 20000

// windows1252High maps bytes 0x80-0x9F, the only range where Windows-1252
// differs from ISO-8859-1. Mailers label one as the other all the time, so
// both are decoded with this table, as browsers do.
var windows1252High = [32]rune{
	'€', 0x81, '‚', 'ƒ', '„', '…', '†', '‡', 'ˆ', '‰', 'Š', '‹', 'Œ', 0x8D, 'Ž', 0x8F,
	0x90, '‘', '’', '“', '”', '•', '–', '—', '˜', '™', 'š', '›', 'œ', 0x9D, 'ž', 'Ÿ',
}

func decodeWindows1252(data []byte) string {
	var out strings.Builder
	out.Grow(len(data) + len(data)/8)
	for _, b := range data {
		switch {
		case b >= 0x80 && b <= 0x9F:
			out.WriteRune(windows1252High[b-0x80])
		default:
			out.WriteRune(rune(b))
		}
	}
	return out.String()
}

// textToUTF8 always returns text PostgreSQL accepts: valid UTF-8, no NULs. A
// single bad byte used to make the insert fail and the e-mail disappear.
func textToUTF8(data []byte, charset string) string {
	charset = strings.ToLower(strings.Trim(strings.TrimSpace(charset), `"'`))
	var text string
	switch charset {
	case "iso-8859-1", "iso-8859-15", "latin1", "windows-1252", "cp1252":
		text = decodeWindows1252(data)
	default:
		if utf8.Valid(data) {
			text = string(data)
		} else {
			// Missing or wrong label: Western text is by far the likeliest.
			text = decodeWindows1252(data)
		}
	}
	return cleanDatabaseText(text)
}

// CleanTextValues cleans every text inside decoded JSON.
func CleanTextValues(value interface{}) interface{} {
	switch typed := value.(type) {
	case string:
		return cleanDatabaseText(typed)
	case map[string]interface{}:
		for key, item := range typed {
			typed[key] = CleanTextValues(item)
		}
	case []interface{}:
		for index, item := range typed {
			typed[index] = CleanTextValues(item)
		}
	}
	return value
}

func cleanDatabaseText(text string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(text, "\uFFFD"), "\x00", "")
}

var emailWordDecoder = &mime.WordDecoder{
	CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
		data, err := io.ReadAll(input)
		if err != nil {
			return nil, err
		}
		return strings.NewReader(textToUTF8(data, charset)), nil
	},
}

func decodeHeader(value string) string {
	decoded, err := emailWordDecoder.DecodeHeader(value)
	if err != nil {
		decoded = value
	}
	return textToUTF8([]byte(decoded), "")
}

var emailAddressPattern = regexp.MustCompile(`[^\s<>"(),;:]+@[^\s<>"(),;:]+`)

// parseEmailSender tolerates malformed From headers; rejecting them dropped
// the whole message.
func parseEmailSender(header string) (string, string) {
	header = textToUTF8([]byte(header), "")
	parser := mail.AddressParser{WordDecoder: emailWordDecoder}
	if address, err := parser.Parse(header); err == nil {
		return cleanDatabaseText(address.Name), strings.ToLower(address.Address)
	}
	if addresses, err := parser.ParseList(header); err == nil && len(addresses) > 0 {
		return cleanDatabaseText(addresses[0].Name), strings.ToLower(addresses[0].Address)
	}
	return "", strings.ToLower(emailAddressPattern.FindString(header))
}

func parseRawEmail(uid uint32, raw []byte) (fetchedEmail, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return fetchedEmail{}, err
	}

	var item fetchedEmail
	item.UID = uid
	item.Subject = decodeHeader(msg.Header.Get("Subject"))
	item.MessageID = cleanDatabaseText(strings.Trim(strings.TrimSpace(msg.Header.Get("Message-Id")), "<>"))
	if date, err := msg.Header.Date(); err == nil {
		item.Date = date
	}
	item.FromName, item.FromEmail = parseEmailSender(msg.Header.Get("From"))

	content := &emailContent{}
	content.read(msg.Header.Get("Content-Type"), msg.Header.Get("Content-Transfer-Encoding"), "", io.LimitReader(msg.Body, maxEmailBytes), 0)
	item.Body = content.text()
	return item, nil
}

// emailContent accumulates the readable parts of a MIME message.
type emailContent struct {
	plain       []string
	html        []string
	attachments []string
}

func (e *emailContent) read(contentType, encoding, disposition string, body io.Reader, depth int) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil && mediaType == "" {
		mediaType = "text/plain"
	}
	if params == nil {
		params = map[string]string{}
	}

	if strings.HasPrefix(mediaType, "multipart/") && params["boundary"] != "" && depth < 10 {
		reader := multipart.NewReader(body, params["boundary"])
		for {
			// NextRawPart keeps the encoding header, so every encoding is
			// undone in a single place below.
			part, err := reader.NextRawPart()
			if err != nil {
				return
			}
			e.read(part.Header.Get("Content-Type"), part.Header.Get("Content-Transfer-Encoding"), part.Header.Get("Content-Disposition"), part, depth+1)
		}
	}

	dispositionType, dispositionParams, _ := mime.ParseMediaType(disposition)
	name := dispositionParams["filename"]
	if name == "" {
		name = params["name"]
	}
	isText := mediaType == "text/plain" || mediaType == "text/html"
	if dispositionType == "attachment" || !isText {
		if name != "" && dispositionType != "inline" {
			e.attachments = append(e.attachments, filepath.Base(decodeHeader(name)))
		}
		return
	}

	data := decodeTransfer(encoding, body)
	text := textToUTF8(data, params["charset"])
	if strings.TrimSpace(text) == "" {
		return
	}
	if mediaType == "text/html" {
		e.html = append(e.html, text)
	} else {
		e.plain = append(e.plain, text)
	}
}

// decodeTransfer keeps whatever was decoded before an error: a truncated
// message is still better than none.
func decodeTransfer(encoding string, body io.Reader) []byte {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		raw, _ := io.ReadAll(body)
		compact := make([]byte, 0, len(raw))
		for _, b := range raw {
			if b > ' ' && b != '=' {
				compact = append(compact, b)
			}
		}
		decoded := make([]byte, base64.RawStdEncoding.DecodedLen(len(compact)))
		n, _ := base64.RawStdEncoding.Decode(decoded, compact)
		return decoded[:n]
	case "quoted-printable":
		data, _ := io.ReadAll(quotedprintable.NewReader(body))
		return data
	default:
		data, _ := io.ReadAll(body)
		return data
	}
}

func (e *emailContent) text() string {
	var body string
	if len(e.plain) > 0 {
		body = cleanEmailBody(strings.Join(e.plain, "\n"))
	} else if len(e.html) > 0 {
		body = cleanEmailBody(htmlToText(strings.Join(e.html, "\n")))
	}
	if len(e.attachments) > 0 {
		body = strings.TrimSpace(body + fmt.Sprintf("\n\n📎 Anexos no e-mail original: %s", strings.Join(e.attachments, ", ")))
	}
	return body
}

var (
	replyHeaderPattern = regexp.MustCompile(`(?i)^(em|on)\s.{0,300}(escreveu|wrote)\s*:$`)
	htmlIgnoredPattern = regexp.MustCompile(`(?is)<(style|script|head|title)\b.*?</(style|script|head|title)\s*>|<!--.*?-->`)
	htmlQuotePattern   = regexp.MustCompile(`(?is)<(blockquote\b|div[^>]*class="[^"]*gmail_quote).*`)
	htmlBreakPattern   = regexp.MustCompile(`(?i)<br\s*/?>|</(p|div|tr|li|h[1-6]|table)\s*>`)
	htmlTagPattern     = regexp.MustCompile(`(?s)<[^>]*>`)
	spacePattern       = regexp.MustCompile(`[ \t\x{00A0}]+`)
	blankLinesPattern  = regexp.MustCompile(`\n{3,}`)
)

// cleanEmailBody drops the quoted history below the reply.
func cleanEmailBody(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	lines := strings.Split(body, "\n")
	var cleaned strings.Builder
	for index, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, ">") {
			continue
		}
		// Clients wrap the "Em ..., Fulano escreveu:" line at 78 columns.
		joined := trimmed
		if index+1 < len(lines) {
			joined += " " + strings.TrimSpace(lines[index+1])
		}
		if cleaned.Len() > 0 && (replyHeaderPattern.MatchString(trimmed) || replyHeaderPattern.MatchString(joined)) {
			break
		}
		cleaned.WriteString(strings.TrimRight(line, " \t"))
		cleaned.WriteByte('\n')
		if cleaned.Len() > maxEmailTextBytes {
			break
		}
	}
	result := strings.TrimSpace(blankLinesPattern.ReplaceAllString(cleaned.String(), "\n\n"))
	if result == "" {
		result = truncatePreview(strings.TrimSpace(body), maxEmailTextBytes)
	}
	return result
}

func htmlToText(value string) string {
	value = htmlIgnoredPattern.ReplaceAllString(value, "")
	if withoutQuote := htmlQuotePattern.ReplaceAllString(value, ""); strings.TrimSpace(htmlTagPattern.ReplaceAllString(withoutQuote, "")) != "" {
		value = withoutQuote
	}
	// Source line breaks mean nothing in HTML; only the tags do.
	value = strings.NewReplacer("\r", " ", "\n", " ").Replace(value)
	value = htmlBreakPattern.ReplaceAllString(value, "\n")
	value = html.UnescapeString(htmlTagPattern.ReplaceAllString(value, " "))
	value = spacePattern.ReplaceAllString(value, " ")
	lines := strings.Split(value, "\n")
	for index := range lines {
		lines[index] = strings.TrimSpace(lines[index])
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}
