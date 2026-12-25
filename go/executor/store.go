package main

// This host's artifact store: registered with the coordinator through the outbox (the coordinator role's S3 key from the
// host-only key file); reachability and capacity go with each poll. Configuration: FLEET_STORE_CONFIG, a JSON file
// {id, zone, bucket, endpoint, localEndpoint, keyFile, capacityBytes, backingPath, requiresLogon}.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"fleet/contract"
	"fleet/obs"
)

// storeFile: FLEET_STORE_CONFIG; a field of another type counts as absent.
type storeFile struct {
	Id            string  `json:"id"`
	Zone          *string `json:"zone"`
	Bucket        *string `json:"bucket"`
	Endpoint      *string `json:"endpoint"`
	LocalEndpoint *string `json:"localEndpoint"`
	KeyFile       string  `json:"keyFile"`
	CapacityBytes *uint64 `json:"capacityBytes"`
	BackingPath   string  `json:"backingPath"`
	RequiresLogon bool    `json:"requiresLogon"`
}

// storeConfig: nil without a config file that holds a JSON object.
func storeConfig() *storeFile {
	p := os.Getenv("FLEET_STORE_CONFIG")
	if p == "" {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	v, err := dec(string(b))
	if _, ok := v.(M); err != nil || !ok {
		return nil
	}
	cfg := typed[storeFile](v)
	return &cfg
}

// endpoint: the store's public endpoint; "" without a config.
func (cfg *storeFile) endpoint() string {
	if cfg == nil {
		return ""
	}
	return str0(cfg.Endpoint)
}

func unquote(v string) string { return strings.Trim(strings.Trim(strings.TrimSpace(v), "'"), `"`) }

// readKey accepts JSON {accessKeyId, secretAccessKey}, env lines, `garage key info` output, or two lines.
func readKey(path string) (string, string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", false
	}
	text := string(b)
	if _, err := dec(text); err == nil {
		k := typedRaw[struct { // JSON that is not an object holds no key
			AccessKeyId     *string `json:"accessKeyId"`
			SecretAccessKey *string `json:"secretAccessKey"`
		}](b)
		return str0(k.AccessKeyId), str0(k.SecretAccessKey), k.AccessKeyId != nil && k.SecretAccessKey != nil
	}
	var id, secret *string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimPrefix(strings.TrimSpace(line), "export ")
		if v, ok := strings.CutPrefix(line, "Key ID:"); ok {
			v = strings.TrimSpace(v)
			id = &v
			continue
		}
		if v, ok := strings.CutPrefix(line, "Secret key:"); ok {
			v = strings.TrimSpace(v)
			secret = &v
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			v = unquote(v)
			if k == "AWS_ACCESS_KEY_ID" {
				id = &v
			} else if k == "AWS_SECRET_ACCESS_KEY" {
				secret = &v
			}
		}
	}
	if id == nil {
		var lines []string
		for _, l := range strings.Split(text, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				lines = append(lines, l)
			}
		}
		if len(lines) == 2 {
			return lines[0], lines[1], true
		}
	}
	if id == nil || secret == nil {
		return "", "", false
	}
	return *id, *secret, true
}

func freeBytes(path string) (uint64, bool) {
	var s unix.Statfs_t
	if unix.Statfs(path, &s) != nil {
		return 0, false
	}
	return uint64(s.Bavail) * uint64(s.Bsize), true
}

// effectiveCapacity: the configured capacity bounded by the free space behind the store; nil when neither is known.
func effectiveCapacity(cfg *storeFile) *int64 {
	c, ok := capacity(cfg)
	if !ok {
		return nil
	}
	v := int64(min(c, uint64(math.MaxInt64)))
	return &v
}

func capacity(cfg *storeFile) (uint64, bool) {
	c, hasC := orU64(cfg.CapacityBytes, 0), cfg.CapacityBytes != nil
	var f uint64
	hasF := false
	if p := cfg.BackingPath; p != "" {
		f, hasF = freeBytes(p)
	}
	switch {
	case hasC && hasF:
		return min(c, f), true
	case hasC:
		return c, true
	case hasF:
		return f, true
	}
	return 0, false
}

const s3EmptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func s3HMAC(k []byte, s string) []byte {
	m := hmac.New(sha256.New, k)
	m.Write([]byte(s))
	return m.Sum(nil)
}

func s3EncodeSegment(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// probeStore: any HTTP answer from the loopback endpoint means the store process is up; Garage answers this anonymous
// GET with 403. store.probe records the result, so the GET has no client span: it would read as a failed coordinator call.
func probeStore(cfg *storeFile) string {
	u := str0(cfg.LocalEndpoint)
	if u == "" {
		return "missing_endpoint"
	}
	req, err := http.NewRequestWithContext(obs.Unrecorded(context.Background()), http.MethodGet, u, nil)
	if err != nil {
		return "transport_error"
	}
	r, err := httpClient(2 * time.Second).Do(req)
	if err != nil {
		if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
			return "timeout"
		}
		return "transport_error"
	}
	r.Body.Close()
	return "http_reply"
}

// storeBucketReachable probes the loopback bucket with a SigV4-authenticated S3 HEAD.
func storeBucketReachable(cfg *storeFile) bool {
	u := str0(cfg.LocalEndpoint)
	bucket := str0(cfg.Bucket)
	if u == "" || bucket == "" {
		return false
	}
	keyID, secret, ok := readKey(cfg.KeyFile)
	if !ok || keyID == "" || secret == "" {
		return false
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.User != nil || parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}
	if host := parsed.Hostname(); host != "localhost" && !net.ParseIP(host).IsLoopback() {
		return false
	}
	path := strings.TrimSuffix(parsed.Path, "/") + "/" + s3EncodeSegment(bucket)
	date := time.Now().UTC().Format("20060102T150405Z")
	day := date[:8]
	const region = "garage"
	const signedHeaders = "host;x-amz-content-sha256;x-amz-date"
	canonHeaders := "host:" + parsed.Host + "\nx-amz-content-sha256:" + s3EmptySHA256 + "\nx-amz-date:" + date + "\n"
	creq := "HEAD\n" + path + "\n\n" + canonHeaders + "\n" + signedHeaders + "\n" + s3EmptySHA256
	creqSum := sha256.Sum256([]byte(creq))
	scope := day + "/" + region + "/s3/aws4_request"
	signingKey := s3HMAC(s3HMAC(s3HMAC(s3HMAC([]byte("AWS4"+secret), day), region), "s3"), "aws4_request")
	sig := hex.EncodeToString(s3HMAC(signingKey, "AWS4-HMAC-SHA256\n"+date+"\n"+scope+"\n"+hex.EncodeToString(creqSum[:])))

	req, err := http.NewRequest("HEAD", parsed.Scheme+"://"+parsed.Host+path, nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-Amz-Date", date)
	req.Header.Set("X-Amz-Content-Sha256", s3EmptySHA256)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+keyID+"/"+scope+", SignedHeaders="+signedHeaders+", Signature="+sig)
	r, err := httpClient(2 * time.Second).Do(req)
	if err != nil {
		return false
	}
	r.Body.Close()
	return r.StatusCode >= 200 && r.StatusCode < 300
}

func storeRegistration(cfg *storeFile, host string) *contract.StoresRequest {
	key, secret, ok := readKey(cfg.KeyFile)
	if !ok {
		return nil
	}
	logon := cfg.RequiresLogon
	return &contract.StoresRequest{HostId: host, Store: contract.StoreRegistration{Id: cfg.Id, Zone: cfg.Zone, Bucket: cfg.Bucket,
		Endpoint: cfg.Endpoint, LocalEndpoint: cfg.LocalEndpoint, AccessKeyId: &key, SecretAccessKey: &secret,
		CapacityBytes: effectiveCapacity(cfg), RequiresLogon: &logon}}
}

func storeReportWithReachability(cfg *storeFile, reachable bool) []contract.StoreReport {
	return []contract.StoreReport{{Id: cfg.Id, Reachable: reachable, CapacityBytes: effectiveCapacity(cfg)}}
}

func storeReport(cfg *storeFile) ([]contract.StoreReport, string) {
	_, probe := obs.Start(context.Background(), "store.probe", obs.KindCheck)
	result := probeStore(cfg)
	probe.Set("fleet.store_key", obs.StoreKey(cfg.Id))
	probe.Set("fleet.store_probe_result", result)
	probe.End(nil)
	return storeReportWithReachability(cfg, result == "http_reply"), probe.TraceID
}
