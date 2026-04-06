package handlers

import "strings"

func normalizePhoneDigits(phone string) string {
	var b strings.Builder
	b.Grow(len(phone))
	for _, r := range phone {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func normalizePhoneInput(phone string) string {
	trimmed := strings.TrimSpace(phone)
	if trimmed == "" {
		return ""
	}

	digits := normalizePhoneDigits(trimmed)
	if digits == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "+") {
		return "+" + digits
	}
	return digits
}

func isSamePhoneNumber(a, b string) bool {
	aDigits := normalizePhoneDigits(a)
	bDigits := normalizePhoneDigits(b)
	if aDigits == "" || bDigits == "" {
		return false
	}
	if aDigits == bDigits {
		return true
	}
	if len(aDigits) >= 10 && len(bDigits) >= 10 {
		return aDigits[len(aDigits)-10:] == bDigits[len(bDigits)-10:]
	}
	return false
}
