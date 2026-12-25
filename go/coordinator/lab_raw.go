package main

import (
	"bytes"
	"encoding/json"
	"slices"
)

// A JSON object of variant overrides, by key. Values are kept as rawOf writes them (keys sorted, no
// HTML escaping), so a digest through canonical and a hash through jsonBytes see what they saw of the decoded object.
//
// rawOf: v as JSON, keys sorted and without HTML escaping (the form canonical gives a decoded value).
func rawOf(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return json.RawMessage(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
}

// labRawObject: raw as an object with each value in rawOf form; ok false when raw is not an object.
func labRawObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '{' {
		return nil, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(t, &m) != nil {
		return nil, false
	}
	for k, x := range m {
		m[k] = rawOf(rawValue(x))
	}
	return m, true
}

// rawObjectOr: raw as an object, or an empty one when it is absent, null or not an object.
func rawObjectOr(raw json.RawMessage) map[string]json.RawMessage {
	if m, ok := labRawObject(raw); ok {
		return m
	}
	return map[string]json.RawMessage{}
}

// rawSet: m has key k with a value other than null.
func rawSet(m map[string]json.RawMessage, k string) bool {
	return rawValue(m[k]) != nil
}

// rawArray: raw is a JSON array.
func rawArray(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && t[0] == '['
}

func rawKeysOnly(m map[string]json.RawMessage, allowed ...string) bool {
	for k := range m {
		if !slices.Contains(allowed, k) {
			return false
		}
	}
	return true
}
