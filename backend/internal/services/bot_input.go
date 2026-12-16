package services

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// inlineSignature matches a formatted sender name on the same line as a
// numeric answer: "*Fulano:* 1" or "*Fulano*: 1".
var inlineSignature = regexp.MustCompile(`^(?:[*_]+[^*_\n]+:[*_]+|[*_]+[^*_\n]+[*_]+:)\s*([^\n]+)$`)

// normalizeBotInput returns what the contact actually answered, without the
// decoration added by the CRM/shared-inbox system they may be writing from.
//
// Those systems sign every message with the attendant's name, so "1" arrives
// as "*Fulano:*\n1" and no flow block comparing the message with "1" matches.
// The stored message keeps its original text; only the bot sees this version.
//
// A "*Name:*" first line is always dropped. Looser signature formats are
// dropped only when the rest is purely numeric (menu option, CNPJ, ticket), so
// ordinary multi-line text is never mistaken for a signature.
func normalizeBotInput(message string) string {
	message = strings.Map(func(r rune) rune {
		switch {
		case r == ' ' || r == ' ':
			return ' '
		case r != '‍' && unicode.Is(unicode.Cf, r):
			return -1 // zero-width and direction marks
		}
		return r
	}, message)
	message = strings.TrimSpace(stripMessageSignature(strings.TrimSpace(message)))

	if match := inlineSignature.FindStringSubmatch(message); match != nil && isNumericAnswer(match[1]) {
		return bareOption(match[1])
	}

	answer := ""
	for _, line := range strings.Split(strings.ReplaceAll(message, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case isNumericAnswer(line):
			if answer != "" {
				return message
			}
			answer = line
		case !looksLikeSignature(line):
			return message
		}
	}
	if answer == "" {
		return message
	}
	return bareOption(answer)
}

// isNumericAnswer reports whether s has digits and no letters.
func isNumericAnswer(s string) bool {
	return strings.IndexFunc(s, unicode.IsDigit) >= 0 && strings.IndexFunc(s, unicode.IsLetter) < 0
}

// looksLikeSignature accepts a fully bold/italic line, a line ending in a
// colon, or a separator made only of symbols.
func looksLikeSignature(line string) bool {
	if strings.IndexFunc(line, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) < 0 {
		return true
	}
	if strings.HasSuffix(line, ":") {
		return true
	}
	first, last := line[0], line[len(line)-1]
	return len(line) > 2 && first == last && (first == '*' || first == '_')
}

// bareOption reduces a decorated menu option ("*1*", "1.", "1️⃣") to its
// digits. Longer numbers keep their formatting.
func bareOption(s string) string {
	s = strings.TrimSpace(s)
	option := stripSymbolEdges(s)
	if len(option) <= 2 {
		if _, err := strconv.Atoi(option); err == nil {
			return option
		}
	}
	return s
}
