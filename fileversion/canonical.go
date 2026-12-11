package fileversion

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"
)

var errCanonical = errors.New("invalid canonical JSON")

// Shape the record-specific subset of Go values into JSON objects. Marshal
// orders string map keys by bytes and provides the on-disk string escaping.
func encodeCanonical(v any) ([]byte, error) {
	value, err := canonicalValue(reflect.ValueOf(v), 0)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

const canonicalMaxDepth = 256

func canonicalValue(v reflect.Value, depth int) (any, error) {
	if depth > canonicalMaxDepth {
		return nil, errCanonical
	}
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		v = v.Elem()
	}
	if !v.IsValid() {
		return nil, nil
	}
	switch x := v.Interface().(type) {
	case json.RawMessage:
		if len(x) == 0 {
			return nil, nil
		}
		return parseCanonical(x)
	case json.Number:
		if strings.ContainsAny(string(x), ".eE") || x == "-0" {
			return nil, errCanonical
		}
		return x, nil
	}
	switch v.Kind() {
	case reflect.Struct:
		fields := make(map[string]any, v.NumField())
		for i := range v.NumField() {
			f := v.Type().Field(i)
			key, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !f.IsExported() || key == "-" {
				continue
			}
			if key == "" {
				key = f.Name
			}
			if _, ok := fields[key]; ok {
				return nil, errCanonical
			}
			x, err := canonicalValue(v.Field(i), depth+1)
			if err != nil {
				return nil, err
			}
			fields[key] = x
		}
		return fields, nil
	case reflect.Slice, reflect.Array:
		items := make([]any, v.Len())
		for i := range items {
			x, err := canonicalValue(v.Index(i), depth+1)
			if err != nil {
				return nil, err
			}
			items[i] = x
		}
		return items, nil
	case reflect.String:
		if !utf8.ValidString(v.String()) {
			return nil, errCanonical
		}
		return v.String(), nil
	case reflect.Bool:
		return v.Bool(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v.Uint(), nil
	default:
		return nil, errCanonical
	}
}

// Comparing both the parsed tokens and the typed value against the wire
// bytes catches escapes normalized by Decoder (including bad surrogates),
// missing fields, and the case-insensitive aliases accepted by Unmarshal.
func decodeCanonical(data []byte, dst any) error {
	if _, err := parseCanonical(data); err != nil {
		return err
	}
	return decodeCanonicalShape(data, dst)
}

func decodeCanonicalShape(data []byte, dst any) error {
	v := reflect.ValueOf(dst)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return errCanonical
	}
	tmp := reflect.New(v.Type().Elem())
	if err := json.Unmarshal(data, tmp.Interface()); err != nil {
		return err
	}
	want, err := encodeCanonical(tmp.Interface())
	if err != nil || !bytes.Equal(data, want) {
		return errCanonical
	}
	v.Elem().Set(tmp.Elem())
	return nil
}

func parseCanonical(data []byte) (any, error) {
	if !utf8.Valid(data) {
		return nil, errCanonical
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	v, err := canonicalToken(d, 0)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errCanonical
	}
	want, err := json.Marshal(v)
	if err != nil || !bytes.Equal(data, want) {
		return nil, errCanonical
	}
	return v, nil
}

func canonicalToken(d *json.Decoder, depth int) (any, error) {
	if depth > canonicalMaxDepth {
		return nil, errCanonical
	}
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch t {
	case json.Delim('{'):
		m := make(map[string]any)
		for d.More() {
			k, err := d.Token()
			key, ok := k.(string)
			if err != nil || !ok {
				return nil, errCanonical
			}
			if _, exists := m[key]; exists {
				return nil, errCanonical
			}
			m[key], err = canonicalToken(d, depth+1)
			if err != nil {
				return nil, err
			}
		}
		return finishCanonical(d, '}', m)
	case json.Delim('['):
		a := []any{}
		for d.More() {
			v, err := canonicalToken(d, depth+1)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		return finishCanonical(d, ']', a)
	default:
		return canonicalValue(reflect.ValueOf(t), depth)
	}
}

func finishCanonical(d *json.Decoder, end json.Delim, v any) (any, error) {
	if t, err := d.Token(); err != nil || t != end {
		return nil, errCanonical
	}
	return v, nil
}
