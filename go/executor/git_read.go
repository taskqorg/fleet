package main

// Git reads of a repository whose connection is Fleet's own (contract.FleetGitConnection). The executor asks the
// coordinator for a token that reads that one repository, keeps it in this process's memory, and hands it to a Git
// process through an inherited pipe: never by environment, arguments, a file or a log. A refusal is an error; the
// host's SSH login is not tried.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"fleet/contract"
)

const (
	gitReadMark = "FLEET_GIT_READ=" // in the variables of gitEnv: which kept token the process gets; gitApply takes it out
	gitReadRuns = "fleetGitRead"    // in ProjectContext.Rest: the project and the execution a token is asked for
	// gitReadHelper answers Git from file descriptor 3, one line for each question, and tells descriptor 4 of a login that
	// GitHub refused.
	gitReadHelper = `!f() { case "$1" in get) read -r p <&3 && echo username=x-access-token && echo "password=$p" ;; erase) echo x >&4 ;; esac; }; f`
)

// gitReadToken is the kept token of one project and repository.
type gitReadToken struct {
	mu               sync.Mutex // held while Fleet is asked, so a slow answer holds up this repository only
	value            string
	ends             time.Time
	refused, refusal *os.File // a pipe: gitReadHelper writes, gitReadAccess reads
}

var gitReads struct {
	url, hostToken string // set by the running executor only
	mu             sync.Mutex
	kept           map[string]*gitReadToken
}

func gitReadKept(key string) *gitReadToken {
	gitReads.mu.Lock()
	defer gitReads.mu.Unlock()
	if gitReads.kept == nil {
		gitReads.kept = map[string]*gitReadToken{}
	}
	t := gitReads.kept[key]
	if t == nil {
		t = &gitReadToken{}
		t.refused, t.refusal, _ = os.Pipe()
		gitReads.kept[key] = t
	}
	return t
}

// gitReadsFor: project with the execution that its Git reads are made for.
func gitReadsFor(project contract.ProjectContext, id, execution string) contract.ProjectContext {
	project.Rest = maps.Clone(project.Rest)
	if project.Rest == nil {
		project.Rest = map[string]json.RawMessage{}
	}
	project.Rest[gitReadRuns] = json.RawMessage(enc([]string{id, execution}))
	return project
}

// gitReadAccess makes sure a token for remote is kept until 10 minutes before its end, and answers its mark.
func gitReadAccess(project contract.ProjectContext, remote string) (string, error) {
	ref, ok := contract.ParseRepoRemote(remote, "github", "")
	var run []string
	_ = json.Unmarshal(project.Rest[gitReadRuns], &run)
	if !ok || ref.Host != "github.com" {
		return "", errors.New("connection-invalid: Fleet reads github.com repositories only")
	}
	if len(run) != 2 || run[1] == "" || gitReads.url == "" {
		return "", errors.New("git-read-refused: no execution asks for this read")
	}
	key := run[0] + " " + strings.ToLower(ref.Slug)
	t := gitReadKept(key)
	t.mu.Lock()
	defer t.mu.Unlock()
	// One read that never waits, and without a deadline: one that passes before the read hides a refusal.
	if pipe, err := t.refused.SyscallConn(); err == nil {
		_ = pipe.Read(func(fd uintptr) bool {
			if n, _ := syscall.Read(int(fd), make([]byte, 64)); n > 0 {
				t.value = ""
			}
			return true
		})
	}
	if t.value != "" && time.Until(t.ends) > 10*time.Minute {
		return gitReadMark + key, nil
	}
	for try := 1; ; try++ { // a coordinator that restarts answers again within the pauses
		reply, again, err := askGitRead(contract.GitReadRequest{ExecutionId: run[1], Remote: remote})
		if err == nil {
			t.value = reply.Token
			t.ends, _ = time.Parse(time.RFC3339, reply.ExpiresAt)
			return gitReadMark + key, nil
		}
		if !again || try == 4 {
			return "", err
		}
		fetchRetryPause()
	}
}

func askGitRead(request contract.GitReadRequest) (_ contract.GitReadReply, again bool, _ error) {
	var reply struct {
		contract.GitReadReply
		Message string `json:"message"`
	}
	resp, err := postJSONCtx(context.Background(), httpClient(30*time.Second), gitReads.url+contract.RouteGitRead.Path, gitReads.hostToken, request)
	if err != nil {
		return reply.GitReadReply, true, errors.New("git-read-unavailable: Fleet did not answer")
	}
	defer resp.Body.Close()
	parsed := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&reply) == nil
	switch {
	case resp.StatusCode == http.StatusOK && parsed && reply.Token != "" && !strings.ContainsAny(reply.Token, " \t\r\n"):
		return reply.GitReadReply, false, nil
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests:
		return contract.GitReadReply{}, true, fmt.Errorf("git-read-unavailable: HTTP %d %s", resp.StatusCode, reply.Message)
	}
	if resp.StatusCode < 400 || reply.Message == "" { // Fleet's own refusal has a message
		return contract.GitReadReply{}, false, fmt.Errorf("%s: %s answered HTTP %d in Fleet's place", contract.GitReadBlocked, contract.RouteGitRead.Path, resp.StatusCode)
	}
	return contract.GitReadReply{}, false, fmt.Errorf("git-read-refused: HTTP %d %s", resp.StatusCode, reply.Message)
}

// useGitRead gives c, a Git process of the executor, the kept token as its only credential. It uses https only.
func useGitRead(c *exec.Cmd, key string) {
	unsetEnv(c, strings.TrimSuffix(gitReadMark, "="))
	limitGit(c, "-c", "credential.helper=", "-c", "credential.https://github.com.helper="+gitReadHelper,
		"-c", "url.https://github.com/.insteadOf=git@github.com:", "-c", "url.https://github.com/.insteadOf=ssh://git@github.com/")
	setEnvKV(c, "GIT_ALLOW_PROTOCOL=https")
	r, w, err := os.Pipe()
	if err != nil {
		c.Err = err
		return
	}
	t := gitReadKept(key)
	t.mu.Lock()
	defer t.mu.Unlock()
	_, _ = w.WriteString(strings.Repeat(t.value+"\n", 4)) // a fetch can connect again, for tags
	_ = w.Close()
	c.ExtraFiles = []*os.File{r, t.refusal} // descriptors 3 and 4 of c; this process closes its copy of 3 when it drops c
}
