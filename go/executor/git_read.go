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
	"time"

	"fleet/contract"
)

const (
	gitReadMark = "FLEET_GIT_READ=" // in the variables of gitEnv: which kept token the process gets; gitApply takes it out
	gitReadRuns = "fleetGitRead"    // in ProjectContext.Rest: the project and the execution a token is asked for
	// gitReadHelper answers Git from file descriptor 3, one line for each question.
	gitReadHelper = `!f() { test "$1" = get && read -r p <&3 && echo username=x-access-token && echo "password=$p"; }; f`
)

var gitReads struct {
	url, hostToken string // set by the running executor only
	mu             sync.Mutex
	kept           map[string]contract.GitReadReply // by project and repository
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
	gitReads.mu.Lock()
	defer gitReads.mu.Unlock()
	if end, err := time.Parse(time.RFC3339, gitReads.kept[key].ExpiresAt); err == nil && time.Until(end) > 10*time.Minute {
		return gitReadMark + key, nil
	}
	for try := 1; ; try++ { // a coordinator that restarts answers again within the pauses
		reply, again, err := askGitRead(contract.GitReadRequest{ExecutionId: run[1], Remote: remote})
		if err == nil {
			if gitReads.kept == nil {
				gitReads.kept = map[string]contract.GitReadReply{}
			}
			gitReads.kept[key] = reply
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
	return contract.GitReadReply{}, false, fmt.Errorf("git-read-refused: HTTP %d %s", resp.StatusCode, reply.Message)
}

// useGitRead gives c, a Git process of the executor, the kept token. An agent can write the checkout's configuration:
// only https is allowed, no SSH and no command as a remote, and the empty helper first drops that configuration's own
// helpers, which would store the token.
func useGitRead(c *exec.Cmd, key string) {
	unsetEnv(c, strings.TrimSuffix(gitReadMark, "="))
	setEnvKV(c, "GIT_ALLOW_PROTOCOL=https", "GIT_CONFIG_COUNT=7", "GIT_CONFIG_KEY_3=credential.helper", "GIT_CONFIG_VALUE_3=",
		"GIT_CONFIG_KEY_4=credential.https://github.com.helper", "GIT_CONFIG_VALUE_4="+gitReadHelper,
		"GIT_CONFIG_KEY_5=url.https://github.com/.insteadOf", "GIT_CONFIG_VALUE_5=git@github.com:",
		"GIT_CONFIG_KEY_6=url.https://github.com/.insteadOf", "GIT_CONFIG_VALUE_6=ssh://git@github.com/")
	r, w, err := os.Pipe()
	if err != nil {
		return // Git then has no login and says so
	}
	gitReads.mu.Lock()
	token := gitReads.kept[key].Token
	gitReads.mu.Unlock()
	_, _ = w.WriteString(strings.Repeat(token+"\n", 4)) // a fetch can connect again, for tags
	_ = w.Close()
	c.ExtraFiles = []*os.File{r} // descriptor 3 of c; this process closes its copy when it drops c
}
