// Package strictjson parses bounded JSON without discarding duplicate names,
// numeric precision, malformed Unicode or trailing values.
package strictjson

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

func Parse(data []byte, maxBytes, maxDepth int) (any, error) {
	return parse(data, maxBytes, maxDepth, false)
}

func parse(data []byte, maxBytes, maxDepth int, foldNames bool) (any, error) {
	if len(data) > maxBytes || !utf8.Valid(data) {
		return nil, fmt.Errorf("invalid JSON size or UTF-8")
	}
	// encoding/json replaces unpaired UTF-16 surrogates. Reject them before decoding.
	inString := false
	for i := 0; i < len(data); i++ {
		if data[i] == '"' {
			inString = !inString
			continue
		}
		if !inString || data[i] != '\\' {
			continue
		}
		i++
		if i >= len(data) {
			return nil, fmt.Errorf("invalid escape")
		}
		if data[i] != 'u' {
			continue
		}
		if i+4 >= len(data) {
			return nil, fmt.Errorf("invalid Unicode escape")
		}
		n, e := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
		if e != nil {
			return nil, fmt.Errorf("invalid Unicode escape")
		}
		i += 4
		if n >= 0xDC00 && n <= 0xDFFF {
			return nil, fmt.Errorf("unpaired surrogate")
		}
		if n >= 0xD800 && n <= 0xDBFF {
			if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
				return nil, fmt.Errorf("unpaired surrogate")
			}
			lo, e := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
			if e != nil || lo < 0xDC00 || lo > 0xDFFF {
				return nil, fmt.Errorf("unpaired surrogate")
			}
			i += 6
		}
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	v, e := value(d, 0, maxDepth, foldNames)
	if e != nil {
		return nil, e
	}
	if _, e = d.Token(); e != io.EOF {
		return nil, fmt.Errorf("trailing JSON")
	}
	return v, nil
}
func value(d *json.Decoder, depth, maxDepth int, foldNames bool) (any, error) {
	t, e := d.Token()
	if e != nil {
		return nil, e
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return t, nil
	}
	if depth >= maxDepth {
		return nil, fmt.Errorf("JSON nesting exceeded")
	}
	switch delim {
	case '{':
		m := map[string]any{}
		for d.More() {
			k, e := d.Token()
			if e != nil {
				return nil, e
			}
			key, ok := k.(string)
			if !ok {
				return nil, fmt.Errorf("invalid member")
			}
			if foldNames {
				key = strings.Map(foldRune, key)
			}
			if _, ok = m[key]; ok {
				return nil, fmt.Errorf("duplicate JSON member")
			}
			v, e := value(d, depth+1, maxDepth, foldNames)
			if e != nil {
				return nil, e
			}
			m[key] = v
		}
		_, e = d.Token()
		return m, e
	case '[':
		a := []any{}
		for d.More() {
			v, e := value(d, depth+1, maxDepth, foldNames)
			if e != nil {
				return nil, e
			}
			a = append(a, v)
		}
		_, e = d.Token()
		return a, e
	}
	return nil, fmt.Errorf("invalid delimiter")
}

// ValidateStruct checks a closed schema for ambiguous names before a
// protocol-specific decoder handles field validation and error reporting.
func ValidateStruct(data []byte, maxBytes, maxDepth int) error {
	_, err := parse(data, maxBytes, maxDepth, true)
	return err
}

// DecodeStruct rejects multiple spellings of a single field, including
// nested fields. Use only for closed schemas without case-sensitive map keys.
// Only the duplicate check folds names. The decoder sees the original bytes.
func DecodeStruct(data []byte, dst any, maxBytes, maxDepth int) error {
	if err := ValidateStruct(data, maxBytes, maxDepth); err != nil {
		return err
	}
	return decodeParsed(data, dst)
}

// Pick the smallest rune in the same case-folding class as encoding/json.
func foldRune(r rune) rune {
	for {
		next := unicode.SimpleFold(r)
		if next <= r {
			return next
		}
		r = next
	}
}

// HasFieldFold checks whether a field occurs on a struct path in a parsed
// document, including a null value. Follow arrays and every case variant of
// the enclosing fields without searching unrelated dictionaries.
func HasFieldFold(v any, field string, path ...string) bool {
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			if HasFieldFold(item, field, path...) {
				return true
			}
		}
	case map[string]any:
		for key, child := range x {
			if strings.EqualFold(key, field) && (len(path) == 0 || HasFieldFold(child, path[0], path[1:]...)) {
				return true
			}
		}
	}
	return false
}

// CheckUniqueFields checks the struct at the root and each struct on path.
// Follow array elements, but leave unrelated maps (such as ACP environment
// variables and Provider options) case-sensitive.
func CheckUniqueFields(v any, path ...string) error {
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			if err := CheckUniqueFields(item, path...); err != nil {
				return err
			}
		}
	case map[string]any:
		seen := make(map[string]struct{}, len(x))
		var child any
		for key, value := range x {
			name := strings.Map(foldRune, key)
			if _, ok := seen[name]; ok {
				return fmt.Errorf("duplicate JSON member")
			}
			seen[name] = struct{}{}
			if len(path) > 0 && strings.EqualFold(key, path[0]) {
				child = value
			}
		}
		if len(path) > 0 {
			return CheckUniqueFields(child, path[1:]...)
		}
	}
	return nil
}

func Decode(data []byte, dst any, maxBytes, maxDepth int) error {
	if _, err := Parse(data, maxBytes, maxDepth); err != nil {
		return err
	}
	return decodeParsed(data, dst)
}

// DecodeEnvelope checks all top-level fields and an optional nested
// struct path. Keys in free-form dictionaries retain their original case.
func DecodeEnvelope(data []byte, dst any, maxBytes, maxDepth int, path ...string) error {
	v, err := Parse(data, maxBytes, maxDepth)
	if err != nil {
		return err
	}
	if err := CheckUniqueFields(v, path...); err != nil {
		return err
	}
	return decodeParsed(data, dst)
}

func decodeParsed(data []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	d.UseNumber()
	return d.Decode(dst)
}
