package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

type resumeRequest struct {
	gw    *fixture
	id    string
	sum   string
	name  string
	total int
}

func newResumeRequest(gw *fixture, payload []byte) resumeRequest {
	return resumeRequest{gw, strconv.FormatInt(time.Now().Unix(), 10) + "-" + randomHex(16), shaHex(payload), "slow.mov", len(payload)}
}

func (r resumeRequest) send(t *testing.T, mode string, offset int, payload []byte, status int, code string) http.Header {
	t.Helper()
	headers := map[string]string{
		contract.UploadModeHeader:   mode,
		contract.UploadIDHeader:     r.id,
		contract.UploadSizeHeader:   strconv.Itoa(r.total),
		contract.UploadOffsetHeader: strconv.Itoa(offset),
	}
	var body io.Reader
	if len(payload) != 0 {
		body = bytes.NewReader(payload)
	} else {
		headers["Content-Type"] = "application/json"
	}
	got, h, _, err := r.gw.upload(body, int64(len(payload)), r.sum, map[string]any{"issue": "TGT-12", "name": r.name}, headers)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, got, status, mode+" status")
	expect(t, h.Get("X-Fleet-Error"), code, mode+" error")
	return h
}

func (r resumeRequest) staged(t *testing.T, want int) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(r.gw.dir, "state/resumable", r.id+"-*.data"))
	if err != nil {
		t.Fatal(err)
	}
	expect(t, len(files), want, "stage files")
}

// An upload resumes at the confirmed offset across a restart; a repeated chunk or commit neither adds bytes nor posts again.
func resumedUpload(t *testing.T) {
	gw, p := newFileFixture(t, nil)
	data := []byte("one MOV: the exact bytes")
	first := data[:8]
	r := newResumeRequest(gw, data)
	offset := func(h http.Header, want int) {
		t.Helper()
		expect(t, h.Get(contract.UploadOffsetHeader), strconv.Itoa(want), "confirmed offset")
	}
	offset(r.send(t, "status", 0, nil, 204, ""), 0)
	offset(r.send(t, "chunk", 0, first, 204, ""), len(first))
	offset(r.send(t, "chunk", 0, first, 204, ""), len(first))
	r.send(t, "commit", 0, nil, 409, "upload-incomplete")
	gw.halt()
	// Simulate a writer that stopped after writing bytes but before recording their offset.
	files, err := filepath.Glob(filepath.Join(gw.dir, "state/resumable", r.id+"-*.data"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one staged file, got %v: %v", files, err)
	}
	f, err := os.OpenFile(files[0], os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("unconfirmed"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	gw.start()
	offset(r.send(t, "status", 0, nil, 204, ""), len(first))
	offset(r.send(t, "chunk", len(first), data[len(first):], 204, ""), len(data))
	gw.halt()
	// Recover the same call after the intent ID was saved but the provider POST was not armed.
	statePath := strings.TrimSuffix(files[0], ".data") + ".state"
	saved, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var pending uploadState
	if err := json.Unmarshal(saved, &pending); err != nil {
		t.Fatal(err)
	}
	pending.CallID, pending.StartedAt = "pending-intent", nowMs()
	if err := writeUploadState(statePath, pending); err != nil {
		t.Fatal(err)
	}
	gw.start()
	call := r.send(t, "commit", 0, nil, 200, "").Get("X-Fleet-Call-Id")
	expect(t, call, pending.CallID, "recovered call ID")
	gw.halt()
	gw.start()
	gw.write(fileSnapshot(p.url, nil, "paused"))
	gw.adoptWritten()
	replay := r.send(t, "commit", 0, nil, 409, "upload-committed")
	expect(t, replay.Get("X-Fleet-Call-Id"), call, "original call")
	expect(t, replay.Get("X-Fleet-Outcome"), "unknown", "repeat outcome")
	changed := r
	changed.name = "renamed.mov"
	changed.send(t, "chunk", 0, first, 409, "upload-binding")
	changed.send(t, "commit", 0, nil, 409, "upload-binding")
	r.staged(t, 0)
	uploads, _ := p.seen()
	expect(t, len(uploads), 1, "provider POSTs")
	expect(t, uploads[0], shaHex(data), "provider hash")
	lines, _ := gw.spool()
	expect(t, len(lines), 2, "recorded phases")
	expect(t, lines[0]["callId"], call, "started call ID")
	expect(t, lines[0]["phase"], "started", "intent phase")
	expect(t, lines[0]["errorCode"], "upload-unfinished", "intent problem")
	expect(t, lines[1]["callId"], call, "completed call ID")
	expect(t, lines[1]["phase"], "completed", "final phase")
}

// Requirement: one of Fleet's own keys, split across two chunks, never reaches a provider.
func keyInUpload(t *testing.T) {
	gw, p := newFileFixture(t, nil)
	input := "some invented-key-a bytes"
	r := newResumeRequest(gw, []byte(input))
	i := strings.Index(input, "key")
	r.send(t, "chunk", 0, []byte(input[:i]), 204, "")
	r.send(t, "chunk", i, []byte(input[i:]), 204, "")
	r.send(t, "commit", 0, nil, 422, "secret-found")
	r.staged(t, 0)
	// One request, with the caller's own token as content and as the file name.
	for _, c := range [][2]string{{"a " + testToken + " b", "log.txt"}, {"clean", testToken + ".txt"}} {
		data := []byte(c[0])
		status, h, _, err := gw.upload(bytes.NewReader(data), int64(len(data)), shaHex(data), map[string]any{"issue": "TGT-12", "name": c[1]}, nil)
		if err != nil || status != 422 || h.Get("X-Fleet-Error") != "secret-found" {
			t.Fatalf("%q as %q: %d %v", c[0], c[1], status, err)
		}
	}
	if _, spool := gw.spool(); strings.Contains(spool, testToken) || strings.Contains(spool, "invented-key-a") {
		t.Fatal("a secret in the spool")
	}
	uploads, _ := p.seen()
	expect(t, len(uploads), 0, "provider POSTs")
}
