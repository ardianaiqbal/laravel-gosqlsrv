// Package reason holds the reason phrases that error responses show for HTTP
// statuses.
package reason

import (
	"cmp"
	"net/http"
)

// Phrase returns the reason phrase for status, such as "Not Found". It uses
// Laravel's own phrase for 500 Server Error, and RFC 9110's names where
// net/http keeps older ones, such as 422 Unprocessable Content.
func Phrase(status int) string {
	switch status {
	case http.StatusRequestEntityTooLarge:
		return "Content Too Large"
	case http.StatusRequestURITooLong:
		return "URI Too Long"
	case http.StatusRequestedRangeNotSatisfiable:
		return "Range Not Satisfiable"
	case http.StatusUnprocessableEntity:
		return "Unprocessable Content"
	case http.StatusInternalServerError:
		return "Server Error"
	}

	return cmp.Or(http.StatusText(status), "Error")
}

// Page returns what an HTML error page shows for status: the error's
// message for a 403, which can explain why access was refused, and the
// status's phrase otherwise.
func Page(status int, message string) string {
	if status == http.StatusForbidden {
		return message
	}

	return Phrase(status)
}
