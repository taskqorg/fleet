package main

// `fleet-executor site-pass <project> <target> --out <file>` (docs/designs/fleet-project-access.md#site-passes): a
// signed-in session for one declared site, as a Playwright storageState file or a curl cookie file. The coordinator
// signs in; this host gets the site's session cookie and never the site's key. A script calls it before every run: it
// answers from the kept pass until half of its life is over, then renews it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"fleet/contract"
)

// sitePassConfirm: how long a kept pass is used without asking Fleet, so a changed site or a withdrawn grant reaches the
// host soon. Fleet answers from memory; the site is not signed in to again.
const sitePassConfirm = time.Hour

// With a valid pass at hand a silent Fleet costs a script sitePassPatience, once per sitePassRetry.
const (
	sitePassPatience = 5 * time.Second
	sitePassRetry    = 5 * time.Minute
)

const sitePassUsage = "usage: site-pass <project> <target> --out <file> [--curl] [--renew]"

var sitePassID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// passHost is where this host's executor reaches the coordinator and proves which host it is.
type passHost struct {
	url, secretFile, keep string
	patience              time.Duration // the wait for Fleet while a kept pass is valid
}

// installedPassHost reads the executor's own env file: a person's shell does not carry its values.
func installedPassHost() (passHost, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return passHost{}, err
	}
	dir := filepath.Join(home, ".config", "fleet")
	file := map[string]string{}
	raw, _ := os.ReadFile(filepath.Join(dir, "executor.env"))
	for _, line := range strings.Split(string(raw), "\n") {
		if k, v, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "export "), "="); ok {
			file[k] = strings.Trim(v, `'"`)
		}
	}
	value := func(k, def string) string {
		if file[k] != "" {
			def = file[k]
		}
		return envOr(k, def)
	}
	return passHost{url: value("FLEET_COORDINATOR_URL", defaultCoordinatorURL), secretFile: value("FLEET_HOST_SECRET_FILE", defaultSecretFile()),
		keep: filepath.Join(dir, "site-pass"), patience: sitePassPatience}, nil
}

func sitePassCLI(args []string) error {
	h, err := installedPassHost()
	if err != nil {
		return err
	}
	return h.run(context.Background(), args, os.Stdout)
}

func (h passHost) run(ctx context.Context, args []string, out io.Writer) error {
	var file string
	var curl, renew bool
	var names []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--out":
			if i++; i < len(args) {
				file = args[i]
			}
		case "--curl":
			curl = true
		case "--renew":
			renew = true
		default:
			names = append(names, args[i])
		}
	}
	if len(names) != 2 || file == "" || !sitePassID.MatchString(names[0]) || !sitePassID.MatchString(names[1]) {
		return errors.New(sitePassUsage)
	}
	pass, note, err := h.pass(ctx, names[0], names[1], renew)
	if err != nil {
		return err
	}
	if err := writePrivate(file, sitePassFile(pass, curl)); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s: signed in until %s (%s). Saved to %s; run the same command before each use, it renews the pass by itself. If the site still asks to sign in, add --renew once.\n",
		pass.Origin, time.UnixMilli(pass.ValidUntil).Format("2006-01-02 15:04 MST"), time.Until(time.UnixMilli(pass.ValidUntil)).Round(time.Minute), file)
	if note != "" {
		fmt.Fprintln(out, note)
	}
	return nil
}

// pass: the kept pass while Fleet confirmed it within the hour and it is in the first half of its life, else the
// coordinator's current one. While the
// coordinator or the site cannot answer, a kept pass that is still valid goes on.
func (h passHost) pass(ctx context.Context, project, target string, renew bool) (contract.SitePass, string, error) {
	keep := filepath.Join(h.keep, project+"+"+target+".json")
	var kept contract.SitePass
	var next time.Time // when to ask Fleet again, kept as the file's modification time
	if st, err := os.Stat(keep); err == nil && private(keep) == nil {
		next = st.ModTime()
		raw, _ := os.ReadFile(keep)
		if json.Unmarshal(raw, &kept) != nil {
			kept = contract.SitePass{}
		}
	}
	now := time.Now()
	valid := !renew && now.UnixMilli() < kept.ValidUntil
	if valid {
		if now.Before(next) {
			return kept, "", nil
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.patience)
		defer cancel()
	}
	pass, refused, err := h.ask(ctx, project, target, renew)
	if err == nil {
		raw, _ := json.Marshal(pass)
		next = now.Add(sitePassConfirm)
		if half := time.UnixMilli(pass.RenewAfter); half.Before(next) {
			next = half
		}
		return pass, "", errors.Join(writePrivate(keep, raw), os.Chtimes(keep, next, next))
	}
	if refused {
		os.Remove(keep)
		return pass, "", err
	}
	if valid {
		next = time.Now().Add(sitePassRetry)
		_ = os.Chtimes(keep, next, next)
		return kept, "Fleet could not confirm it now, the kept pass goes on: " + err.Error(), nil
	}
	return pass, "", err
}

// ask: refused is a no in Fleet's own words, which alone ends a kept pass; anything else, an edge page included, may
// work later.
func (h passHost) ask(ctx context.Context, project, target string, renew bool) (pass contract.SitePass, refused bool, err error) {
	say := func(cause, next string) error {
		return fmt.Errorf("No pass for project %s, target %s: %s. Next: %s.", project, target, cause, next)
	}
	base, err := url.Parse(h.url)
	if err != nil || base.Scheme != "https" && !(base.Scheme == "http" && (base.Hostname() == "127.0.0.1" || base.Hostname() == "::1" || base.Hostname() == "localhost")) {
		return pass, false, say("the coordinator address of this host is not https", "correct FLEET_COORDINATOR_URL in the executor's env file")
	}
	token, err := hostSecret(h.secretFile)
	if err != nil {
		return pass, false, say("this program may not read the host's Fleet secret", "in a Fleet run open the site with project-browser; elsewhere run it as the user of the Fleet executor")
	}
	request := contract.BrowserAccessRequest{Managed: new(true), Pass: new(true), ProjectId: project, TargetId: &target}
	if renew {
		request.Renew = &renew
	}
	resp, err := postJSONCtx(ctx, httpClient(30*time.Second), h.url+contract.RouteBrowserAccess.Path, token, request)
	if err != nil {
		return pass, false, say("Fleet did not answer", "try again in a minute")
	}
	defer resp.Body.Close()
	var reply struct {
		contract.BrowserAccessReply
		StatusCode int    `json:"statusCode"`
		Message    string `json:"message"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	parsed := err == nil && json.Unmarshal(raw, &reply) == nil
	switch {
	case resp.StatusCode == http.StatusOK && parsed && reply.Pass != nil && contract.ValidHTTPSBrowserOrigin(reply.Pass.Origin) && reply.Pass.Cookie != "":
		return *reply.Pass, false, nil
	case parsed && reply.Message != "" && (strings.HasPrefix(reply.Message, "No pass for ") || strings.HasPrefix(reply.Message, "No new pass for ")):
		return pass, resp.StatusCode < 500, errors.New(reply.Message)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		if parsed && reply.StatusCode == resp.StatusCode && reply.Message != "" {
			return pass, true, say("Fleet does not accept this host: "+reply.Message, "check the host in System › Hosts")
		}
		return pass, false, say(fmt.Sprintf("something in front of Fleet answered HTTP %d", resp.StatusCode), "try again in a minute")
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusBadRequest:
		return pass, false, say("the coordinator does not serve passes yet", "update it to this program's release")
	}
	return pass, false, say(fmt.Sprintf("Fleet answered HTTP %d", resp.StatusCode), "try again in a minute")
}

// sitePassFile: Playwright's storageState, or a cookie file for curl -b. Both name the one host, so neither client
// sends the session elsewhere, a redirect included.
func sitePassFile(pass contract.SitePass, curl bool) []byte {
	host := strings.TrimPrefix(pass.Origin, "https://")
	if u, err := url.Parse(pass.Origin); err == nil {
		host = u.Hostname()
	}
	if curl {
		return fmt.Appendf(nil, "# Netscape HTTP Cookie File\n#HttpOnly_%s\tFALSE\t/\tTRUE\t%d\tCF_Authorization\t%s\n", host, pass.ValidUntil/1000, pass.Cookie)
	}
	raw, _ := json.Marshal(M{"cookies": []M{{"name": "CF_Authorization", "value": pass.Cookie, "domain": host, "path": "/",
		"expires": pass.ValidUntil / 1000, "httpOnly": true, "secure": true, "sameSite": "Lax"}}, "origins": []M{}})
	return raw
}

// writePrivate replaces path with a 0600 file in one step, so a reader sees the old content or the new.
func writePrivate(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".site-pass-") // created 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(content)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
