package platform

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxBodyBytes caps a JSON request body.
const MaxBodyBytes = 1 << 20

// WriteJSON writes v as JSON with the given status. A v that cannot be written as JSON is a mistake in the program: it
// is logged and answered 500, not an empty 200.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	var b bytes.Buffer
	if err := json.NewEncoder(&b).Encode(v); err != nil {
		slog.Error("an answer could not be written as JSON", "err", err)
		WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "Something went wrong. Please try again later.")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b.Bytes())
}

// DecodeJSON reads exactly one JSON value into v. Unknown fields are ignored (as Spring does). A body of just null,
// with anything after the value, or with a zero character (\u0000) in a text, which Postgres cannot store, is refused.
// So is one that names a field twice, also as "planId" and "PlanID": whoever checks such a request before us (the gateway,
// a log, a person) may see one value where we would take the other. And so are texts that are not UTF-8.
// On failure it has already written the answer (400, or 413 for a body over MaxBodyBytes) and returns false.
func DecodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeJSON(w, r, v, false, false)
}

// DecodeOptionalJSON is DecodeJSON for a body that may be left out (a DELETE's): v stays as it is then.
func DecodeOptionalJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeJSON(w, r, v, true, false)
}

// DecodeJSONAnyText is DecodeJSON for a route that takes texts as they are and deals with zero characters itself (the
// audit trail: a record is never refused for what somebody typed).
func DecodeJSONAnyText(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeJSON(w, r, v, false, true)
}

// zeroCharacter: is there an escaped zero character in this JSON? (\\u0000, with the backslash itself escaped, is none.)
func zeroCharacter(raw []byte) bool {
	for i := 0; i+1 < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		if bytes.HasPrefix(raw[i:], []byte(`\u0000`)) {
			return true
		}
		i++ // what is escaped
	}
	return false
}

// asSent reads JSON as encoding/json always did, but takes nothing that can be read in two ways.
var asSent = jsonv2.JoinOptions(json.DefaultOptionsV1(), jsontext.AllowDuplicateNames(false))

func decodeJSON(w http.ResponseWriter, r *http.Request, v any, optional, anyText bool) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	var raw json.RawMessage
	err := dec.Decode(&raw)
	if err == nil {
		// one value only: the next token must be the end of the body
		if _, next := dec.Token(); !errors.Is(next, io.EOF) {
			var tooBig *http.MaxBytesError
			if errors.As(next, &tooBig) {
				err = next
			} else {
				WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "The request body must be a single JSON value.")
				return false
			}
		}
	}
	if optional && err == io.EOF { // no body at all
		return true
	}
	if err == nil && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if optional {
			return true
		}
		err = io.EOF
	}
	if err == nil && !anyText && zeroCharacter(raw) {
		WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "The request body contains a character that is not allowed.")
		return false
	}
	if err == nil && anyText {
		err = json.Unmarshal(raw, v)
	} else if err == nil {
		// half an emoji, which a browser that cuts a text sends as \ud83c, is no reason to refuse: it becomes a � as always
		if !utf8.Valid(raw) {
			WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "The request body contains text that is not valid UTF-8.")
			return false
		}
		err = jsonv2.Unmarshal(raw, v, asSent)
	}
	if err != nil {
		msg := "The request body is not valid JSON."
		var tooBig *http.MaxBytesError
		switch {
		case errors.As(err, &tooBig):
			WriteError(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "The request body is too large.")
			return false
		case errors.Is(err, io.EOF):
			msg = "The request body is empty."
		case strings.Contains(err.Error(), jsontext.ErrDuplicateName.Error()): // the old kind of error, which wraps nothing
			msg = "The request body contains the same field twice."
		case strings.Contains(err.Error(), "cannot unmarshal"):
			msg = "A field in the request body has the wrong type."
		}
		WriteError(w, http.StatusBadRequest, "INVALID_INPUT", msg)
		return false
	}
	return true
}

// LocalTime is a UTC wall-clock time written like Java's LocalDateTime ("2026-11-17T04:54:07.148123"), which is
// what the monolith's JSON and its "timestamp without time zone" columns use. The monolith's clock is UTC.
type LocalTime struct{ time.Time }

const localLayout = "2006-01-02T15:04:05.999999"

// Now is the current time truncated to microseconds (what Postgres keeps).
func Now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

func (t LocalTime) MarshalJSON() ([]byte, error) {
	if t.IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(t.UTC().Format(localLayout))
}

// UnmarshalJSON reads null as the zero time (marshalled back as null).
func (t *LocalTime) UnmarshalJSON(b []byte) error {
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		t.Time = time.Time{}
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	parsed, err := ParseLocalTime(s)
	if err != nil {
		return err
	}
	t.Time = parsed
	return nil
}

// ParseLocalTime accepts "2026-10-01T10:00:00[.ffffff]" (taken as UTC) or an RFC 3339 time with a zone.
func ParseLocalTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	// Java's LocalDateTime.toString() drops zero seconds ("2026-10-01T10:00"), so accept that too
	for _, layout := range []string{localLayout, "2006-01-02T15:04"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, errors.New("expected a date-time like 2026-10-01T10:00:00")
}

// LocalTimePtr wraps an optional time; nil marshals as null.
func LocalTimePtr(t *time.Time) *LocalTime {
	if t == nil {
		return nil
	}
	return &LocalTime{*t}
}

// Page is the monolith's PageResponse.
type Page[T any] struct {
	Items      []T   `json:"items"`
	Page       int   `json:"page"`
	Size       int   `json:"size"`
	TotalItems int64 `json:"totalItems"`
	TotalPages int   `json:"totalPages"`
}

// NewPage fills the totals like Spring's Page.
func NewPage[T any](items []T, page, size int, total int64) Page[T] {
	if items == nil {
		items = []T{}
	}
	pages := 0
	if size > 0 {
		pages = int((total + int64(size) - 1) / int64(size))
	}
	return Page[T]{Items: items, Page: page, Size: size, TotalItems: total, TotalPages: pages}
}
