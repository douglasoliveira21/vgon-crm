package services

import (
	"errors"
	"strings"
)

// ErrInvalidPhone is returned when what was typed cannot be a phone number.
var ErrInvalidPhone = errors.New("Telefone inválido. Informe o número com DDD")

// ValidPhone checks a phone already normalized by NormalizeEvolutionPhone.
func ValidPhone(phone string) bool {
	return len(phone) >= 8 && len(phone) <= 15 && nonDigitPhoneChars.FindString(phone) == ""
}

// PhoneSearchPatterns turns a search typed as a phone, in any format, into the
// LIKE patterns that find it among the stored digits, with and without the
// "nono dígito". It returns an empty list when the search is not a phone.
func PhoneSearchPatterns(term string) []string {
	patterns := []string{}
	for _, r := range term {
		if (r < '0' || r > '9') && !strings.ContainsRune(" ()+-.", r) {
			return patterns
		}
	}
	digits := strings.TrimLeft(nonDigitPhoneChars.ReplaceAllString(term, ""), "0")
	if len(digits) < 4 {
		return patterns
	}
	patterns = append(patterns, "%"+digits+"%")
	if len(digits) >= 10 {
		if variant := BrazilianPhoneNinthDigitVariant(NormalizeEvolutionPhone(digits)); variant != "" {
			patterns = append(patterns, variant)
		}
	}
	return patterns
}

// PhoneKeySQL is the expression that makes two ways of writing the same number
// equal: only digits, with the country code and without the "nono dígito".
func PhoneKeySQL(column string) string {
	digits := `regexp_replace(COALESCE(` + column + `, ''), '\D', '', 'g')`
	return `regexp_replace(CASE WHEN length(` + digits + `) IN (10, 11) THEN '55' || ` + digits + ` ELSE ` + digits + ` END, '^(55\d{2})9(\d{8})$', '\1\2')`
}
