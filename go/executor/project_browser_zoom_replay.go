package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"fleet/contract"
	"fleet/obs"
)

// Page zoom needs full Chrome, which runs only inside the PrivateNetwork replay unit
// (deploy/infrastructure/fleet-browser-zoom-replay@.service), never in the host's network.
const (
	zoomReplaySocketPath = "/run/fleet-browser-zoom-replay/replay.sock"
	fullChromeZoomSHA256 = "59e3b43f8b3aaa292238fbdcfb36a93127debd53e212510dcdc2cc8812b4b57e"
	zoomJournalPrefix    = "private-zoom:"
	zoomBrowserMemory    = contract.QuestionsZoomMemory // MemoryMax of the installed private zoom service.
)

//go:embed project_browser_zoom_replay.cjs
var zoomReplayScript string

//go:embed project_browser_questions_replay.cjs
var questionsReplayScript string

// zoomReplaySocket is the replay unit's socket where an administrator installed it, else empty.
func zoomReplaySocket() string {
	path := envOr("FLEET_ZOOM_REPLAY_SOCKET", zoomReplaySocketPath)
	if info, err := os.Stat(path); runtime.GOOS != "linux" || err != nil || info.Mode()&os.ModeSocket == 0 {
		return ""
	}
	return path
}

// runZoomReplayWorker serves one request on stdin and stdout, which systemd connects to the accepted socket.
func runZoomReplayWorker([]string) error {
	request, err := questionsZoomRequest(os.Stdin, os.Stdout)
	if err != nil {
		return err
	}
	admitted := request != nil
	if !admitted {
		admitted, err = waitZoomAdmission()
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if admitted {
		watchZoomSocket(cancel)
	}
	if err := useManagedTools(); err != nil {
		return err
	}
	chrome, err := trustedMCPExecutable(envOr("FLEET_BROWSER_ZOOM_EXECUTABLE",
		filepath.Join(releaseHarnesses().root, "tools", "chromium-full", fullChromeZoomSHA256, "chrome-linux64", "chrome")))
	if err != nil {
		return errors.New("zoom replay: full Chrome is not staged")
	}
	home, err := os.MkdirTemp("", "zoom-replay-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	cmd := obs.Command("node", "-e", zoomUnitScript+questionsReplayScript+zoomReplayScript,
		enc(M{"module": os.Getenv("FLEET_PLAYWRIGHT_MODULE"), "executable": chrome, "questionsAuthorized": request != nil}))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + home, "LANG=C.UTF-8"}
	var input io.Reader = os.Stdin
	if request != nil {
		input = bytes.NewReader(request)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, os.Stdout, os.Stderr
	if admitted {
		// systemd owns the unit's whole cgroup, including detached Chrome
		// helpers. End the worker promptly if its admitted peer disappears.
		return boundedRunContext(ctx, cmd.Cmd, 0)
	}
	return obs.RunCmd(cmd.Cmd)
}
