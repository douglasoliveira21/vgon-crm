package services

import (
	"fmt"
	"regexp"
	"strings"
)

// Since July 2026 the Receita also issues CNPJs whose first twelve positions
// may hold letters; the two check digits are still numbers.
var cnpjPattern = regexp.MustCompile(`^[0-9A-Z]{12}[0-9]{2}$`)

// CleanCNPJ drops punctuation and upper-cases what is left.
func CleanCNPJ(value string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '0' && r <= '9', r >= 'A' && r <= 'Z':
			return r
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		}
		return -1
	}, value)
}

// IsCNPJ reports whether value has the shape of a CNPJ, old or new.
func IsCNPJ(value string) bool { return cnpjPattern.MatchString(CleanCNPJ(value)) }

// FormatCNPJ adds the usual punctuation, or returns value as it came when it
// is not a CNPJ.
func FormatCNPJ(value string) string {
	c := CleanCNPJ(value)
	if !cnpjPattern.MatchString(c) {
		return value
	}
	return fmt.Sprintf("%s.%s.%s/%s-%s", c[0:2], c[2:5], c[5:8], c[8:12], c[12:14])
}

// cnpjFromMessage finds the CNPJ in what a customer typed ("é 11.222...").
// Ordinary words can have 14 letters, so one with letters must also have
// correct check digits. Returns "" when there is none.
func cnpjFromMessage(message string) string {
	if digits := onlyDigits(message); len(digits) == 14 {
		return digits
	}
	for _, candidate := range append(strings.Fields(message), message) {
		if c := CleanCNPJ(candidate); cnpjPattern.MatchString(c) && validCNPJDigits(c) {
			return c
		}
	}
	return ""
}

func validCNPJDigits(cnpj string) bool {
	for length := 12; length < 14; length++ {
		sum, weight := 0, 2
		for i := length - 1; i >= 0; i-- {
			sum += int(cnpj[i]-'0') * weight
			if weight++; weight > 9 {
				weight = 2
			}
		}
		digit := 0
		if rest := sum % 11; rest >= 2 {
			digit = 11 - rest
		}
		if int(cnpj[length]-'0') != digit {
			return false
		}
	}
	return true
}
