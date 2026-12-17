package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/colony-2/c2j/internal/resourceretry"
	"github.com/colony-2/c2j/internal/workerscratch"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/gitprofile"
	"github.com/colony-2/c2j/pkg/shellcmd"
)

type RunRequest struct {
	// ResourceRetry permits restart only if this process never started. A
	// launched process must supply its own negotiated affirmative evidence.
	ResourceRetry bool
	// StopTreeOnFailure also ends managed children after exit 1, which can
	// carry a negotiated resource control. Output may still be in the pipes.
	StopTreeOnFailure    bool
	StopTreeOnAnyFailure bool
	// CleanEnv is for preparation subprocesses that must not inherit worker state.
	// Commands in this mode must use an absolute executable path.
	CleanEnv bool
	// StopTreeOnExitCode ends remaining managed children after this control exit.
	StopTreeOnExitCode int
	WorkspaceRoot      string
	WorkingDir         string
	Shell              string
	Run                string
	Command            []string
	Env                map[string]string
	Stdin              []byte
	Capture            *Capture
	BeforeStart        func(context.Context) error
	OnStart            func(time.Time)
}

func ExecuteProcess(ctx context.Context, req RunRequest) (stdout, stderr []byte, runErr error) {
	if scope := gitprofile.FromContext(ctx); scope != nil {
		release := scope.RetainRedaction()
		defer release()
		defer func() {
			stdout = []byte(scope.Redact(string(stdout)))
			stderr = []byte(scope.Redact(string(stderr)))
			runErr = resourceretry.Redact(runErr, scope.Error)
		}()
	}
	if req.Capture != nil {
		defer func() { req.Capture.Err = runErr; req.Capture.seal() }()
	}
	workspaceRoot := strings.TrimSpace(req.WorkspaceRoot)
	workingDir := strings.TrimSpace(req.WorkingDir)
	if workspaceRoot == "" {
		workspaceRoot = workingDir
	}
	if workingDir == "" {
		workingDir = workspaceRoot
	}
	if workspaceRoot == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, nil, err
		}
		workspaceRoot = wd
		workingDir = wd
	}

	if req.Capture != nil {
		req.Capture.Request = RunRequest{WorkingDir: workingDir, Shell: req.Shell, Run: req.Run, Command: append([]string(nil), req.Command...)}
	}
	return executeOnHost(ctx, req, workingDir)
}

func executeOnHost(ctx context.Context, req RunRequest, workingDir string) ([]byte, []byte, error) {
	if !req.CleanEnv {
		req.Env = withContextEnv(ctx, req.Env)
	}
	cmd, err := buildExecCommand(req)
	if err != nil {
		return nil, nil, err
	}
	if req.Capture != nil && len(req.Command) == 0 {
		req.Capture.Request.Shell = cmd.Args[0]
	}
	cmd.Dir = workingDir
	cmd.Env = BuildProcessEnv(req.Env)
	if req.CleanEnv {
		if !filepath.IsAbs(cmd.Path) {
			return nil, nil, fmt.Errorf("clean environment requires an absolute executable")
		}
		cmd.Env = []string{}
		for k, v := range req.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	unset, _ := ctx.Value(unsetEnvKey{}).([]string)
	for _, name := range unset {
		filtered := cmd.Env[:0]
		for _, entry := range cmd.Env {
			if !strings.HasPrefix(entry, name+"=") {
				filtered = append(filtered, entry)
			}
		}
		cmd.Env = filtered
	}
	if len(req.Stdin) > 0 {
		// Input bytes are independent of the protected execution environment.
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}
	if !req.CleanEnv {
		if python, ok := ctx.Value(pythonEnvironmentKey{}).(string); ok {
			filtered := cmd.Env[:0]
			for _, entry := range cmd.Env {
				name, _, _ := strings.Cut(entry, "=")
				if name == "PYTHONPATH" || name == "PYTHONHOME" || name == "PYTHONUSERBASE" || name == "PYTHONNOUSERSITE" || name == "VIRTUAL_ENV" {
					continue
				}
				filtered = append(filtered, entry)
			}
			cmd.Env = append(filtered, "VIRTUAL_ENV="+python, "PYTHONNOUSERSITE=1")
		}
		cmd.Env = gitprofile.Env(ctx, cmd.Env)
	}
	// This capability belongs to the runner, after every inherited, authored,
	// tool and omitted-variable layer. Input environment cannot negotiate it.
	filtered := cmd.Env[:0]
	for _, entry := range cmd.Env {
		if !strings.HasPrefix(entry, resourceretry.CapabilityEnv+"=") {
			filtered = append(filtered, entry)
		}
	}
	cmd.Env = filtered
	if req.ResourceRetry && CheckedTreeCleanupSupported && resourceretry.Supported(ctx) {
		cmd.Env = append(cmd.Env, resourceretry.CapabilityEnv+"=1")
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	results := func() ([]byte, []byte) { return stdout.Bytes(), stderr.Bytes() }
	if req.Capture != nil {
		cmd.Stdout = req.Capture.writer(0)
		cmd.Stderr = req.Capture.writer(1)
		results = func() ([]byte, []byte) { return req.Capture.RawBytes(0), req.Capture.RawBytes(1) }
	}
	// Observe the shell's exit before waiting for inherited output pipes. A
	// background child can keep those pipes open after a control exit.
	var readers, writers []*os.File
	var destinations []io.Writer
	if req.StopTreeOnExitCode > 0 || req.StopTreeOnFailure || req.StopTreeOnAnyFailure {
		destinations = []io.Writer{cmd.Stdout, cmd.Stderr}
		for i := range destinations {
			r, w, e := os.Pipe()
			if e != nil {
				return nil, nil, e
			}
			defer r.Close()
			defer w.Close()
			readers, writers = append(readers, r), append(writers, w)
			if i == 0 {
				cmd.Stdout = w
			} else {
				cmd.Stderr = w
			}
		}
	}
	finish := func(err error) ([]byte, []byte, error) { out, diagnostic := results(); return out, diagnostic, err }
	configureProcessTree(cmd)
	if req.BeforeStart != nil {
		if err := req.BeforeStart(ctx); err != nil {
			return finish(err)
		}
	}
	if req.Capture != nil {
		req.Capture.LaunchAttempted = true
	}
	started := time.Now()
	finishScratch, err := workerscratch.Start(ctx, cmd, func() error { return startProcess(ctx, cmd) })
	if err != nil {
		if req.ResourceRetry && ctx.Err() == nil && resourceretry.CreationFailure(err) {
			return finish(resourceretry.Restart("local_spawn", "launch"))
		}
		return finish(err)
	}
	defer finishScratch()
	if req.OnStart != nil {
		req.OnStart(started)
	}
	drained := make(chan struct{}, len(readers))
	for i, reader := range readers {
		_ = writers[i].Close()
		go func() {
			_, _ = io.Copy(destinations[i], reader)
			drained <- struct{}{}
		}()
	}
	if req.Capture != nil {
		req.Capture.Started = started.UTC()
		req.Capture.Launched = true
		defer func() { req.Capture.Duration = time.Since(started) }()
	}

	waitCh := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		var exit *exec.ExitError
		if errors.As(err, &exit) && (req.StopTreeOnAnyFailure || req.StopTreeOnFailure && exit.ExitCode() == 1 ||
			req.StopTreeOnExitCode > 0 && exit.ExitCode() == req.StopTreeOnExitCode) {
			cleanupErr := cleanupExitedProcessTree(ctx, cmd)
			if req.Capture != nil {
				req.Capture.TreeCleanupError = cleanupErr
				req.Capture.TreeCleanupComplete = cleanupErr == nil
			}
			if cleanupErr != nil {
				for _, reader := range readers {
					_ = reader.Close()
				}
				if req.Capture == nil {
					err = errors.Join(err, cleanupErr)
				}
			}
		}
		for range readers {
			<-drained
		}
		waitCh <- err
	}()

	select {
	case err := <-waitCh:
		return finish(err)
	case <-ctx.Done():
		terminateProcessTree(cmd)
		select {
		case <-waitCh:
		case <-time.After(processTerminationGrace):
			killProcessTree(cmd)
			<-waitCh
		}
		cause := context.Cause(ctx)
		if cause == nil {
			cause = ctx.Err()
		}
		return finish(fmt.Errorf("process canceled: %w", cause))
	}
}

// A private context seam allows tests to reject Start without exhausting the host.
type startProcessKey struct{}

func startProcess(ctx context.Context, cmd *exec.Cmd) error {
	if start, ok := ctx.Value(startProcessKey{}).(func(*exec.Cmd) error); ok {
		return start(cmd)
	}
	return cmd.Start()
}

type stopExitedProcessTreeKey struct{}

func cleanupExitedProcessTree(ctx context.Context, cmd *exec.Cmd) error {
	if stop, ok := ctx.Value(stopExitedProcessTreeKey{}).(func(*exec.Cmd) error); ok {
		return stop(cmd)
	}
	return stopExitedProcessTree(cmd)
}

func BuildProcessEnv(env map[string]string) []string {
	merged := BuildProcessEnvMap(env)
	keys := make([]string, 0, len(merged))
	for key := range merged {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, fmt.Sprintf("%s=%s", key, merged[key]))
	}
	return out
}

func BuildProcessEnvMap(env map[string]string) map[string]string {
	merged := map[string]string{}
	for _, item := range os.Environ() {
		key, value, ok := strings.Cut(item, "=")
		if !ok || key == "" {
			continue
		}
		merged[key] = value
	}
	for key, value := range env {
		merged[key] = value
	}
	return merged
}

func buildExecCommand(req RunRequest) (*exec.Cmd, error) {
	argv, err := buildExecArgv(req)
	if err != nil {
		return nil, err
	}
	if req.CleanEnv && !filepath.IsAbs(argv[0]) {
		return nil, fmt.Errorf("clean environment requires an absolute executable")
	}
	if !strings.ContainsRune(argv[0], os.PathSeparator) && req.Env["PATH"] != "" {
		for _, dir := range filepath.SplitList(req.Env["PATH"]) {
			if dir == "" {
				continue
			}
			p := filepath.Join(dir, argv[0])
			if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
				argv[0] = p
				break
			}
		}
	}
	return exec.Command(argv[0], argv[1:]...), nil
}

func buildExecArgv(req RunRequest) ([]string, error) {
	if len(req.Command) > 0 {
		return append([]string{}, req.Command...), nil
	}

	run := strings.TrimSpace(req.Run)
	if run == "" {
		return nil, fmt.Errorf("command is required")
	}

	return shellcmd.BuildArgv(req.Shell, run)
}

func ContainsOpVisibleSentinel(value interface{}) bool {
	switch v := value.(type) {
	case string:
		return strings.Contains(v, contextual.OpWorkdirPathSentinel) ||
			strings.Contains(v, contextual.OpWorktreePathSentinel) ||
			strings.Contains(v, contextual.OpArtifactInboxSentinel) ||
			strings.Contains(v, contextual.OpArtifactOutboxSentinel)
	case map[string]interface{}:
		for key, item := range v {
			if ContainsOpVisibleSentinel(key) || ContainsOpVisibleSentinel(item) {
				return true
			}
		}
	case []interface{}:
		for _, item := range v {
			if ContainsOpVisibleSentinel(item) {
				return true
			}
		}
	}
	return false
}

// WithToolPath binds tools to one invocation, without mutating os.Environ.
func WithToolPath(ctx context.Context, path string) context.Context {
	return WithToolEnvironment(ctx, path, nil)
}

type toolPathKey struct{}

type toolEnvironment struct {
	path      string
	variables map[string]string
}

// WithToolEnvironment binds native activation and executable selection only to
// this invocation. Explicit op variables override activation scalar defaults.
func WithToolEnvironment(ctx context.Context, path string, variables map[string]string) context.Context {
	copy := make(map[string]string, len(variables))
	for k, v := range variables {
		copy[k] = v
	}
	return context.WithValue(ctx, toolPathKey{}, toolEnvironment{path, copy})
}

func HasPreparedLaunchEnvironment(ctx context.Context) bool {
	tools, _ := ctx.Value(toolPathKey{}).(toolEnvironment)
	python, _ := ctx.Value(pythonEnvironmentKey{}).(string)
	return tools.path != "" || len(tools.variables) != 0 || python != ""
}

func withContextEnv(ctx context.Context, env map[string]string) map[string]string {
	tools, ok := ctx.Value(toolPathKey{}).(toolEnvironment)
	if !ok {
		return env
	}
	out := BuildProcessEnvMap(nil)
	basePath := out["PATH"]
	for k, v := range tools.variables {
		out[k] = v
	}
	for k, v := range env {
		out[k] = v
	}
	if path, ok := env["PATH"]; ok {
		basePath = path
	}
	var paths []string
	pythonBin := ""
	if python, ok := ctx.Value(pythonEnvironmentKey{}).(string); ok {
		pythonBin = filepath.Join(python, "bin")
	}
	for _, path := range []string{tools.path, pythonBin, tools.variables["PATH"], basePath} {
		if path != "" {
			paths = append(paths, path)
		}
	}
	out["PATH"] = strings.Join(paths, string(os.PathListSeparator))
	return out
}

type unsetEnvKey struct{}

// WithUnsetEnv suppresses omitted secret variables after inherited and explicit
// environment values have been merged, without changing the runner environment.
func WithUnsetEnv(ctx context.Context, names []string) context.Context {
	return context.WithValue(ctx, unsetEnvKey{}, append([]string(nil), names...))
}

func WithAdditionalUnsetEnv(ctx context.Context, name string) context.Context {
	names, _ := ctx.Value(unsetEnvKey{}).([]string)
	return WithUnsetEnv(ctx, append(append([]string(nil), names...), name))
}
