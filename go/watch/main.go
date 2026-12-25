// fleet-watch reads one page of Fleet changes for an external machine PM.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"

	"fleet/contract"
	"fleet/obs"
)

func main() {
	obs.Main("fleet-watch", "")
	cache, _ := os.UserCacheDir()
	obs.SetSink(obs.Spool(filepath.Join(cache, "fleet-watch", "spans"))) // ponytail: bounded; nothing drains it yet
	flags := flag.NewFlagSet("fleet-watch", flag.ExitOnError)
	origin := flags.String("origin", "https://fleet.ufobe.com", "trusted Fleet HTTPS origin")
	var request contract.ChangesSinceRequest
	flags.Func("cursor", "resume from this Fleet cursor (omit to read the head)", func(value string) error {
		cursor, err := strconv.ParseInt(value, 10, 64)
		if err != nil || cursor < 0 {
			return errors.New("cursor must be a nonnegative integer")
		}
		request.Cursor = &cursor
		return nil
	})
	flags.Func("limit", "maximum changes per page (API default when omitted)", func(value string) error {
		limit, err := strconv.ParseInt(value, 10, 64)
		if err != nil || limit < 1 {
			return errors.New("limit must be a positive integer")
		}
		request.Limit = &limit
		return nil
	})
	flags.Parse(os.Args[1:])
	if flags.NArg() != 0 {
		flags.Usage()
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := poll(ctx, os.Stdout, *origin, os.Getenv("CF_ACCESS_CLIENT_ID"), os.Getenv("CF_ACCESS_CLIENT_SECRET"), request)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fleet-watch:", err)
		os.Exit(1)
	}
}

func poll(ctx context.Context, out io.Writer, origin, clientID, clientSecret string, request contract.ChangesSinceRequest) error {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.EscapedPath() != "" && u.EscapedPath() != "/") || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("origin must be an HTTPS origin without credentials, a path, query or fragment")
	}
	if clientID == "" || clientSecret == "" {
		return errors.New("CF_ACCESS_CLIENT_ID and CF_ACCESS_CLIENT_SECRET are required")
	}
	canonicalOrigin := u.Scheme + "://" + u.Host
	body, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("encode changes_since request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, canonicalOrigin+"/api/ops/changes_since", bytes.NewReader(body))
	if err != nil {
		return errors.New("cannot construct Fleet changes_since request")
	}
	req.Header.Set("Origin", canonicalOrigin)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("CF-Access-Client-Id", clientID)
	req.Header.Set("CF-Access-Client-Secret", clientSecret)
	client := obs.Client("fleet", &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Fleet changes_since HTTP request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// The Access edge can answer with HTML or reflect request data. Keep its body private.
		return fmt.Errorf("Fleet changes_since returned HTTP %d", resp.StatusCode)
	}
	page, err := io.ReadAll(resp.Body)
	if err != nil {
		return errors.New("could not read the Fleet changes_since page")
	}
	// Check the checkpoint fields and preserve the full wire page for clients of newer Fleet versions.
	var envelope struct {
		Cursor  *int64            `json:"cursor"`
		Changes []json.RawMessage `json:"changes"`
		Held    bool              `json:"held"`
		Resync  bool              `json:"resync"`
	}
	if err := json.Unmarshal(page, &envelope); err != nil || envelope.Cursor == nil || *envelope.Cursor < 0 || envelope.Changes == nil {
		return errors.New("Fleet returned an invalid changes_since page")
	}
	if err := json.NewEncoder(out).Encode(json.RawMessage(page)); err != nil {
		return fmt.Errorf("write Fleet changes_since page: %w", err)
	}
	return nil
}
