package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/harnessrelease"
)

func (e *executor) selectsNativeBun(c contract.Command) bool {
	sp, err := startPayload(c)
	if err != nil || sp.NativeBun == nil || !*sp.NativeBun {
		return false
	}
	if run := c.Run(); run != nil && str0(run.ExperimentId) != "" {
		return false
	}
	project, err := projectContext(sp.Project)
	return err == nil && nativeBunSelected(str0(sp.ProjectId), e.host, typedRaw[string](sp.AgentConfig["id"]), project)
}

func nativeBunSelected(projectID, hostID, profile string, project contract.ProjectContext) bool {
	return projectID == harnessrelease.NativeBunProject && hostID == harnessrelease.NativeBunHost &&
		profile == "coding-worker" && slices.ContainsFunc(project.Environments, func(env contract.ProjectEnvironment) bool {
		return str0(env.HostId) == hostID && str0(env.NativeBun) == harnessrelease.NativeBunVersion
	})
}

func (e *executor) provisionNativeBun(ctx context.Context) (string, error) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return "", fmt.Errorf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	asset := harnessrelease.NativeBunAsset()
	// Separate digest roots keep a future pin from pruning the binary of a running worker.
	cache := filepath.Join(e.root, "native-tools", harnessrelease.NativeBunProject, asset.Digest())
	binary, err := stagePinnedAsset(ctx, harnessrelease.ProjectTools, "bun", cache, asset)
	if err != nil {
		return "", err
	}
	return canon(filepath.Dir(binary))
}

func applyNativeToolPath(cmd *exec.Cmd, dir string) {
	for _, entry := range cmd.Env {
		if path, ok := strings.CutPrefix(entry, "PATH="); ok {
			setEnv(cmd, "PATH", nativeToolPath(dir, path))
			return
		}
	}
	setEnv(cmd, "PATH", dir)
}

func nativeToolPath(dir, inherited string) string {
	if inherited == "" {
		return dir
	}
	return dir + string(os.PathListSeparator) + inherited
}

type nativeBunStart struct {
	body               M
	execution, session string
}

type nativeBunResult struct {
	dir string
	err error
}

type nativeBunPreparation struct {
	starts []nativeBunStart
	result <-chan nativeBunResult
}

// Share one install among accepted starts. The command loop alone launches or stops the queued runs.
func (e *executor) prepareNativeBun(start nativeBunStart, provision func(context.Context) (string, error)) error {
	// Take the deferred start's fence while runOrFail still holds the admission fence.
	if !e.updateDrain.Enter(false) {
		return fmt.Errorf("native-bun-unready: executor activation sealed")
	}
	e.nativeBun.starts = append(e.nativeBun.starts, start)
	if e.nativeBun.result == nil {
		result := make(chan nativeBunResult, 1)
		e.nativeBun.result = result
		ctx := e.baseCtx()
		errtrack.Go("native-bun.provision", func() {
			dir, err := provision(ctx)
			result <- nativeBunResult{dir: dir, err: err}
		})
	}
	return nil
}

// Finish accepted starts within exchange's heartbeat and drain fence, just like direct starts.
func (e *executor) finishNativeBunPreparation(ctx context.Context) error {
	select {
	case result := <-e.nativeBun.result:
		starts := e.nativeBun.starts
		e.nativeBun = nativeBunPreparation{}
		defer func() {
			for range starts {
				e.updateDrain.Leave()
			}
		}()
		for _, start := range starts {
			if ctx.Err() != nil {
				return nil // the next executor reconciles the accepted commands
			}
			cmd := typedCommand(start.body)
			var err error
			if result.err != nil {
				err = fmt.Errorf("native-bun-unready: %w", result.err)
			} else {
				payload, _ := start.body["payload"].(M)
				err = e.start(cmd, cmd.Id(), start.execution, start.session, payload, result.dir)
			}
			if err := e.settleCommandError(start.body, err); err != nil {
				// A command may have been partly applied. Reconcile the journal before admitting more work.
				return tickFailed{err}
			}
		}
	default:
	}
	return nil
}

func (e *executor) stopNativeBunStart(c contract.Command, execution, session string) (bool, error) {
	index := slices.IndexFunc(e.nativeBun.starts, func(start nativeBunStart) bool {
		return start.execution == execution && start.session == session
	})
	if index < 0 {
		return false, nil
	}
	start := typedCommand(e.nativeBun.starts[index].body)
	if err := e.inTx(func() error {
		if err := e.finish(start, "stopped", ""); err != nil {
			return err
		}
		return e.finish(c, "stopped", "")
	}); err != nil {
		return true, tickFailed{err}
	}
	e.nativeBun.starts = slices.Delete(e.nativeBun.starts, index, index+1)
	e.updateDrain.Leave()
	return true, nil
}
