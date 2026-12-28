// Package httpjson writes the JSON and problem+json responses shared by the
// Control Plane API and the Agent's internal HTTP surface (api.md §2).
package httpjson

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// The error catalog is closed (api.md §2). A new situation needs a spec change,
// not a new code.
var problems = map[string]struct {
	status int
	title  string
}{
	"invalid_request":     {http.StatusBadRequest, "Invalid request"},
	"unauthenticated":     {http.StatusUnauthorized, "Unauthenticated"},
	"permission_denied":   {http.StatusForbidden, "Permission denied"},
	"not_found":           {http.StatusNotFound, "Not found"},
	"conflict":            {http.StatusConflict, "Conflict"},
	"precondition_failed": {http.StatusPreconditionFailed, "Precondition failed"},
	"payload_too_large":   {http.StatusRequestEntityTooLarge, "Payload too large"},
	"unsupported":         {http.StatusUnprocessableEntity, "Unsupported"},
	"quota_exceeded":      {http.StatusTooManyRequests, "Quota exceeded"},
	"rate_limited":        {http.StatusTooManyRequests, "Rate limited"},
	"internal":            {http.StatusInternalServerError, "Internal error"},
	"unavailable":         {http.StatusServiceUnavailable, "Unavailable"},
}

// Title returns the problem title for a catalog code.
func Title(code string) string { return problems[code].title }

// CodeForStatus returns the catalog code for an HTTP status.
func CodeForStatus(status int) string {
	for code, p := range problems {
		if p.status == status {
			return code
		}
	}
	return "internal"
}

// Problem writes one problem+json response. An unknown code becomes internal.
func Problem(w http.ResponseWriter, code, detail string) {
	ProblemWith(w, code, detail, nil)
}

// ProblemWith writes a problem+json response with additional extension
// members, such as the Git credential's authorize_url (api.md §3). A name that
// would shadow a standard member is ignored.
func ProblemWith(w http.ResponseWriter, code, detail string, extra map[string]any) {
	p, ok := problems[code]
	if !ok {
		p, code = problems["internal"], "internal"
	}
	body := map[string]any{
		"type":   "about:blank",
		"title":  p.title,
		"status": p.status,
		"code":   code,
	}
	if detail != "" {
		body["detail"] = detail
	}
	for name, value := range extra {
		if _, standard := body[name]; !standard {
			body[name] = value
		}
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.status)
	_ = json.NewEncoder(w).Encode(body)
}

// JSON writes one JSON response.
func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// MaxBody bounds a request body read by Decode (1 MiB).
const MaxBody = 1 << 20

// Decode rejects unknown fields and trailing data so a typo in a request
// fails loudly instead of being silently ignored.
func Decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, MaxBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			Problem(w, "payload_too_large", "request body exceeds 1 MiB")
			return false
		}
		Problem(w, "invalid_request", "invalid JSON body: "+err.Error())
		return false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		Problem(w, "invalid_request", "body must contain exactly one JSON object")
		return false
	}
	return true
}
