package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"strconv"

	"fleet/coordinator/db"
)

type payloadContentRef struct {
	Source []string        `json:"source,omitempty"`
	Path   []string        `json:"path,omitempty"`
	Skill  string          `json:"skill_id"`
	Digest string          `json:"content_sha256"`
	Body   json.RawMessage `json:"content,omitempty"`
}

func payloadSHA(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func payloadScope(project, subject *string) string {
	if project != nil {
		return "p:" + *project
	}
	return "e:" + deref(subject)
}

func compactCommandKind(kind string) bool {
	return kind == "start" || kind == "resume" || kind == "steer"
}

func compactEventKind(kind string) bool {
	return kind == "thread.started" || kind == "preparation"
}

// The reference list is column metadata, never a marker an executor can forge
// in its JSON. Null placeholders retain object and array locations verbatim.
func compactTextPayload(q *Request, kind string, command bool, project, execution *string, raw []byte) ([]byte, []byte, error) {
	var root map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil, nil, err
	}
	refs := []payloadContentRef{}
	bodies := []payloadContentRef{}
	add := func(path []string, id string, value any) any {
		raw := jsonBytes(value)
		digest := payloadSHA(raw)
		if s, ok := value.(string); ok {
			digest = payloadSHA([]byte(s))
		}
		refs = append(refs, payloadContentRef{Path: slices.Clone(path), Skill: id, Digest: digest})
		bodies = append(bodies, payloadContentRef{Skill: id, Digest: digest, Body: raw})
		return nil
	}
	if command {
		payload, _ := root["payload"].(map[string]any)
		for _, key := range []string{"instructions", "text", "connections", "fleetOperations"} {
			if v, ok := payload[key]; ok && len(jsonBytes(v)) >= 256 {
				payload[key] = add([]string{"payload", key}, key, v)
			}
		}
		for _, key := range []string{"agentConfig", "project"} {
			obj, _ := payload[key].(map[string]any)
			if s, ok := obj["instructions"].(string); ok && s != "" {
				obj["instructions"] = add([]string{"payload", key, "instructions"}, "instructions", s)
			}
		}
		skills, _ := payload["skills"].([]any)
		for i, value := range skills {
			skill, _ := value.(map[string]any)
			id, _ := skill["id"].(string)
			if s, ok := skill["text"].(string); ok && id != "" {
				skill["text"] = add([]string{"payload", "skills", strconv.Itoa(i), "text"}, id, s)
			}
		}
	} else {
		data, _ := root["data"].(map[string]any)
		if kind == "thread.started" {
			n, _ := data["fleetNormalized"].(map[string]any)
			wrapper, _ := n["native"].(map[string]any)
			original, hasOriginal := data["native"]
			mirror, hasMirror := wrapper["native"]
			if hasOriginal && hasMirror && reflect.DeepEqual(original, mirror) {
				wrapper["native"] = nil
				refs = append(refs, payloadContentRef{Path: []string{"data", "fleetNormalized", "native", "native"},
					Source: []string{"data", "native"}})
			}
			if hasOriginal {
				data["native"] = compactLongText(original, []string{"data", "native"}, add)
			}
			if v, ok := n["native"]; ok {
				n["native"] = compactLongText(v, []string{"data", "fleetNormalized", "native"}, add)
			}
			// Copies must follow their source's content references.
			if len(refs) > 1 && refs[0].Source != nil {
				mirror := refs[0]
				refs = append(refs[1:], mirror)
			}
		} else {
			for _, key := range []string{"requested", "applied"} {
				obj, _ := data[key].(map[string]any)
				if s, ok := obj["instructions"].(string); ok && s != "" {
					obj["instructions"] = add([]string{"data", key, "instructions"}, "instructions", s)
				}
			}
		}
	}
	if len(refs) == 0 {
		return raw, jsonBytes(refs), nil
	}
	var err error
	if len(bodies) > 0 {
		err = q.db().PayloadContentPut(q.ctx(), db.PayloadContentPutParams{Scope: payloadScope(project, execution), Bodies: jsonBytes(bodies)})
	}
	return jsonBytes(root), jsonBytes(refs), err
}

func compactLongText(v any, path []string, add func([]string, string, any) any) any {
	switch x := v.(type) {
	case string:
		if len(x) >= 256 {
			return add(path, "native-text", x)
		}
	case map[string]any:
		for k, value := range x {
			x[k] = compactLongText(value, append(path, k), add)
		}
	case []any:
		for i, value := range x {
			x[i] = compactLongText(value, append(path, strconv.Itoa(i)), add)
		}
	}
	return v
}

func restoreTextPayload(q *Request, project, execution *string, payload, refs []byte) ([]byte, error) {
	if len(refs) == 0 || bytes.Equal(refs, []byte("[]")) {
		return payload, nil
	}
	return q.db().PayloadRestore(q.ctx(), db.PayloadRestoreParams{
		Payload: payload, Refs: refs, Scope: payloadScope(project, execution),
	})
}
