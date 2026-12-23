package server

import "time"

// apiTime renders a timestamp as RFC 3339 with its zone offset, so a browser
// in another timezone reads the same instant.
func apiTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

func apiTimePtr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return apiTime(*t)
}
