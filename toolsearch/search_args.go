package toolsearch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

type searchArgs struct {
	Query string `json:"query"`
	Limit *int   `json:"limit,omitempty"`
	Mode  string `json:"mode,omitempty"`
}

// parseSearchArgs validates the model's call: top-level object with only
// known fields, a non-empty query of at most maxQueryRunes, an optional
// limit within [1,maxLimit], and an empty or bm25 mode.
func parseSearchArgs(args json.RawMessage, maxLimit int) (string, int, error) {
	dec := json.NewDecoder(bytes.NewReader(args))
	if tok, err := dec.Token(); err != nil {
		return "", 0, fmt.Errorf("invalid arguments: expected a JSON object with query, limit and mode fields: %v", err)
	} else if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return "", 0, fmt.Errorf("invalid arguments: expected a JSON object with query, limit and mode fields")
	}
	seen := make(map[string]struct{}, 3)
	fields := make(map[string]json.RawMessage, 3)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", 0, fmt.Errorf("invalid arguments: %v", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return "", 0, fmt.Errorf("invalid arguments: object keys must be strings")
		}
		if _, dup := seen[key]; dup {
			return "", 0, fmt.Errorf("duplicate field %q", key)
		}
		seen[key] = struct{}{}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return "", 0, fmt.Errorf("invalid arguments: %v", err)
		}
		fields[key] = raw
	}
	if _, err := dec.Token(); err != nil {
		return "", 0, fmt.Errorf("invalid arguments: %v", err)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return "", 0, fmt.Errorf("invalid arguments: unexpected trailing content")
	}
	for key := range fields {
		switch key {
		case "query", "limit", "mode":
		default:
			return "", 0, fmt.Errorf("unknown field %q", key)
		}
	}
	raw, ok := fields["query"]
	if !ok {
		return "", 0, fmt.Errorf("query is required")
	}
	if isNull(raw) {
		return "", 0, fmt.Errorf("query must not be null")
	}
	var query string
	if err := json.Unmarshal(raw, &query); err != nil {
		return "", 0, fmt.Errorf("query must be a string: %v", err)
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return "", 0, fmt.Errorf("query must be a non-empty string")
	}
	if utf8.RuneCountInString(query) > maxQueryRunes {
		return "", 0, fmt.Errorf("query exceeds %d runes", maxQueryRunes)
	}
	limit := maxLimit
	if raw, ok := fields["limit"]; ok {
		if isNull(raw) {
			return "", 0, fmt.Errorf("limit must not be null")
		}
		// JSON Schema treats 1.0 and 1e0 as integers; validate the exact
		// decimal value (no float rounding) before applying the bounds.
		var v any
		decNum := json.NewDecoder(bytes.NewReader(raw))
		decNum.UseNumber()
		if err := decNum.Decode(&v); err != nil {
			return "", 0, fmt.Errorf("limit must be an integer: %v", err)
		}
		num, ok := v.(json.Number)
		if !ok {
			return "", 0, fmt.Errorf("limit must be a number")
		}
		rat, ok := ratFromNumber(normalizeNumberLiteral(num.String()))
		if !ok || !rat.IsInt() {
			return "", 0, fmt.Errorf("limit must be an integer")
		}
		n := rat.Num()
		if !n.IsInt64() || n.Int64() < 1 || n.Int64() > int64(maxLimit) {
			return "", 0, fmt.Errorf("limit must be between 1 and %d", maxLimit)
		}
		limit = int(n.Int64())
	}
	if raw, ok := fields["mode"]; ok {
		if isNull(raw) {
			return "", 0, fmt.Errorf("mode must not be null")
		}
		var mode string
		if err := json.Unmarshal(raw, &mode); err != nil {
			return "", 0, fmt.Errorf("mode must be a string: %v", err)
		}
		if mode != "bm25" {
			return "", 0, fmt.Errorf("unsupported mode %q; only bm25 is available", mode)
		}
	}
	return query, limit, nil
}

// isNull reports whether the raw JSON value is a bare null.
func isNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}
