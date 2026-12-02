package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// The reference list is column metadata. Null placeholders retain object and array locations.
func compactTextPayload(q *Request, kind string, command bool, project, execution *string, raw []byte) ([]byte, []byte, error) {
	var root rawObject
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, nil, err
	}
	refs := []payloadContentRef{}
	bodies := []payloadContentRef{}
	add := func(path []string, id string, value json.RawMessage) json.RawMessage {
		digest := payloadSHA(value)
		var text *string
		if json.Unmarshal(value, &text) == nil && text != nil {
			digest = payloadSHA([]byte(*text))
		}
		refs = append(refs, payloadContentRef{Path: slices.Clone(path), Skill: id, Digest: digest})
		bodies = append(bodies, payloadContentRef{Skill: id, Digest: digest, Body: value})
		return json.RawMessage("null")
	}
	if command {
		if payload := root.object("payload"); payload != nil {
			compactCommandText(payload, add)
			root["payload"] = jsonBytes(payload)
		}
	} else if data := root.object("data"); data != nil {
		if kind == "thread.started" {
			mirror := compactThreadText(data, add)
			if mirror != nil {
				refs = append(refs, *mirror)
			}
		} else {
			for _, key := range []string{"requested", "applied"} {
				obj := data.object(key)
				if obj.text("instructions") != "" {
					obj["instructions"] = add([]string{"data", key, "instructions"}, "instructions", obj["instructions"])
					data[key] = jsonBytes(obj)
				}
			}
		}
		root["data"] = jsonBytes(data)
	}
	if len(refs) == 0 {
		return raw, jsonBytes(refs), nil
	}
	var err error
	if len(bodies) > 0 {
		params := db.PayloadContentPutParams{Scope: payloadScope(project, execution), Bodies: jsonBytes(bodies)}
		err = putPayloadContent(q, params)
	}
	return jsonBytes(root), jsonBytes(refs), err
}

func putPayloadContent(q *Request, params db.PayloadContentPutParams) error {
	if timing, _ := q.baseCtx().Value(payloadStorageTimingKey{}).(*payloadStorageTiming); timing != nil {
		defer timing.contentPut.start()()
	}
	return q.db().PayloadContentPut(q.ctx(), params)
}

type addPayloadRef func([]string, string, json.RawMessage) json.RawMessage

func compactCommandText(payload rawObject, add addPayloadRef) {
	for _, key := range []string{"instructions", "text", "connections", "fleetOperations"} {
		if v := payload[key]; len(v) >= 256 {
			payload[key] = add([]string{"payload", key}, key, v)
		}
	}
	for _, key := range []string{"agentConfig", "project"} {
		obj := payload.object(key)
		if obj.text("instructions") != "" {
			obj["instructions"] = add([]string{"payload", key, "instructions"}, "instructions", obj["instructions"])
			payload[key] = jsonBytes(obj)
		}
	}
	var skills []json.RawMessage
	if json.Unmarshal(payload["skills"], &skills) != nil || len(skills) == 0 {
		return
	}
	for i, raw := range skills {
		var skill rawObject
		if json.Unmarshal(raw, &skill) != nil || skill.text("id") == "" {
			continue
		}
		if _, ok := skill.str("text"); ok {
			skill["text"] = add([]string{"payload", "skills", strconv.Itoa(i), "text"}, skill.text("id"), skill["text"])
			skills[i] = jsonBytes(skill)
		}
	}
	payload["skills"] = jsonBytes(skills)
}

func compactThreadText(data rawObject, add addPayloadRef) *payloadContentRef {
	var mirror *payloadContentRef
	n := data.object("fleetNormalized")
	wrapper := n.object("native")
	original := data["native"]
	if len(original) > 0 && bytes.Equal(original, wrapper["native"]) {
		wrapper["native"] = json.RawMessage("null")
		n["native"] = jsonBytes(wrapper)
		mirror = &payloadContentRef{
			Path: []string{"data", "fleetNormalized", "native", "native"}, Source: []string{"data", "native"},
		}
	}
	if len(original) > 0 {
		data["native"] = compactLongText(original, []string{"data", "native"}, add)
	}
	if native := n["native"]; len(native) > 0 {
		n["native"] = compactLongText(native, []string{"data", "fleetNormalized", "native"}, add)
		data["fleetNormalized"] = jsonBytes(n)
	}
	return mirror
}

func compactLongText(raw json.RawMessage, path []string, add addPayloadRef) json.RawMessage {
	v := bytes.TrimSpace(raw)
	if len(v) == 0 {
		return raw
	}
	switch v[0] {
	case '"':
		var text string
		if len(v) >= 256 && json.Unmarshal(v, &text) == nil && len(text) >= 256 {
			return add(path, "native-text", v)
		}
	case '{':
		var obj rawObject
		if json.Unmarshal(v, &obj) == nil {
			for k, value := range obj {
				obj[k] = compactLongText(value, append(path, k), add)
			}
			return jsonBytes(obj)
		}
	case '[':
		var items []json.RawMessage
		if json.Unmarshal(v, &items) == nil {
			for i, value := range items {
				items[i] = compactLongText(value, append(path, strconv.Itoa(i)), add)
			}
			return jsonBytes(items)
		}
	}
	return raw
}

func restoreTextPayload(q *Request, project, execution *string, payload, refs []byte) ([]byte, error) {
	if len(refs) == 0 || bytes.Equal(refs, []byte("[]")) {
		return payload, nil
	}
	return q.db().PayloadRestore(q.ctx(), db.PayloadRestoreParams{
		Payload: payload, Refs: refs, Scope: payloadScope(project, execution),
	})
}
