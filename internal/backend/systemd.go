package backend

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Systemd runs each ephemeral runner natively on the host (so deploy jobs can
// reach host services), isolated in its own transient systemd unit with
// hard CPU/memory/task limits and placed under a low-priority slice.
//
// Per job it hard-links a pre-extracted runner template (near-zero disk and
// time), starts it via `systemd-run --wait`, and deletes the directory when
// the runner exits.
type Systemd struct {
	Template string   // extracted actions/runner directory
	JobsDir  string   // parent of per-job copies
	RunAs    string   // unix user jobs run as
	Slice    string   // e.g. runlight.slice
	Env      []string // KEY=VALUE injected into every job (PATH, GOCACHE...)
	Nice     int
	// Elevate is the command prefix used to call systemd-run/systemctl, e.g.
	// ["sudo","-n"]. Empty when the daemon already runs as root.
	Elevate    []string
	RuntimeMax time.Duration
	// NoSwap forbids jobs from using swap (MemorySwapMax=0): their cold pages
	// are reclaimed or the job is OOM-killed instead of filling the swap.
	NoSwap bool
	Log    *slog.Logger
	exited chan string
	mu     sync.Mutex // serializes slot creation, stop and startup sweep
}

func NewSystemd(template, jobsDir, runAs string, log *slog.Logger) *Systemd {
	return &Systemd{
		Template: template, JobsDir: jobsDir, RunAs: runAs,
		Elevate: []string{"sudo", "-n"}, Log: log, exited: make(chan string, 256),
	}
}

func (s *Systemd) Exited() <-chan string { return s.exited }

func unitName(name string) string { return name + ".service" }

// runArgs builds the systemd-run argument list (pure, unit-tested).
func (s *Systemd) runArgs(sp Spec, jobDir string) []string {
	a := []string{
		"systemd-run", "--wait", "--collect", "--quiet",
		"--unit=" + name2unit(sp.Name),
		"--uid=" + s.RunAs, "--gid=" + s.RunAs,
		"--working-directory=" + jobDir,
		"-p", "TasksMax=4096",
		"-p", "Nice=" + strconv.Itoa(s.Nice),
	}
	if s.Slice != "" {
		a = append(a, "--slice="+s.Slice)
	}
	if sp.CPUs > 0 {
		a = append(a, "-p", fmt.Sprintf("CPUQuota=%d%%", int(sp.CPUs*100)))
	}
	if sp.MemoryMB > 0 {
		a = append(a, "-p", fmt.Sprintf("MemoryHigh=%dM", sp.MemoryMB*85/100),
			"-p", fmt.Sprintf("MemoryMax=%dM", sp.MemoryMB))
	}
	if s.RuntimeMax > 0 {
		a = append(a, "-p", fmt.Sprintf("RuntimeMaxSec=%d", int(s.RuntimeMax.Seconds())))
	}
	if s.NoSwap {
		a = append(a, "-p", "MemorySwapMax=0")
	}
	hasTmp := false
	for _, e := range s.Env {
		a = append(a, "--setenv="+e)
		if strings.HasPrefix(e, "TMPDIR=") {
			hasTmp = true
		}
	}
	// Per-job TMPDIR on disk (inside the job dir, deleted with it) unless Env
	// already sets one: the explicit Env value wins.
	if !hasTmp {
		a = append(a, "--setenv=TMPDIR="+jobTmp(jobDir))
	}
	// The JIT credential travels via a 0600 file consumed (and removed) by the
	// wrapper, so it never shows up in argv, `ps` or `systemctl show`.
	a = append(a, "/bin/sh", "-c",
		`J=$(cat .jit); rm -f .jit; ACTIONS_RUNNER_INPUT_JITCONFIG="$J" exec ./run.sh`)
	return a
}

func name2unit(n string) string { return n }

// jobTmp is the per-job TMPDIR.
func jobTmp(jobDir string) string { return filepath.Join(jobDir, "tmp") }

// makeJobTmp creates the job's TMPDIR (0700) owned by RunAs. When the daemon
// is not root and cannot chown, it falls back to the elevation prefix.
func (s *Systemd) makeJobTmp(ctx context.Context, jobDir string) error {
	dir := jobTmp(jobDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// The job dir is a hard-linked copy of the template: never chmod/chown
	// through a symlink that could have come along with it.
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("job tmp %s is not a plain directory", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	u, err := user.Lookup(s.RunAs)
	if err != nil {
		return nil
	}
	uid, e1 := strconv.Atoi(u.Uid)
	gid, e2 := strconv.Atoi(u.Gid)
	if e1 != nil || e2 != nil {
		return nil // not a unix account (non-Linux dev machine)
	}
	if os.Lchown(dir, uid, gid) == nil {
		return nil
	}
	if len(s.Elevate) > 0 {
		args := append(append([]string{}, s.Elevate...), "chown", u.Uid+":"+u.Gid, dir)
		if out, err := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("chown job tmp: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// cloneJob uses a fresh directory inside the stable slot. Jobs sometimes leave
// root-owned files behind; reusing the slot itself as cp's destination would
// nest the template and leave run.sh missing. A new generation neither
// reuses the old workspace nor needs privileged recursive cleanup.
func (s *Systemd) cloneJob(ctx context.Context, name string) (string, error) {
	if !validName(name) {
		return "", fmt.Errorf("unsafe runner name %q", name)
	}
	if err := os.MkdirAll(s.JobsDir, 0o755); err != nil {
		return "", err
	}
	slot := filepath.Join(s.JobsDir, name)
	if err := os.MkdirAll(slot, 0o755); err != nil {
		return "", err
	}
	fi, err := os.Lstat(slot)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("slot %s is not a plain directory", slot)
	}
	jobDir, err := os.MkdirTemp(slot, "work-")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(jobDir, 0o755); err != nil {
		_ = os.RemoveAll(jobDir)
		return "", err
	}
	if out, err := exec.CommandContext(ctx, "cp", "-al", "--", s.Template+string(os.PathSeparator)+".", jobDir).CombinedOutput(); err != nil {
		_ = os.RemoveAll(jobDir)
		return "", fmt.Errorf("clone template: %w: %s", err, strings.TrimSpace(string(out)))
	}
	fi, err = os.Lstat(filepath.Join(jobDir, "run.sh"))
	if err != nil || !fi.Mode().IsRegular() {
		_ = os.RemoveAll(jobDir)
		return "", fmt.Errorf("clone template: run.sh missing or not a regular file")
	}
	return jobDir, nil
}

func (s *Systemd) Start(ctx context.Context, sp Spec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	jobDir, err := s.cloneJob(ctx, sp.Name)
	if err != nil {
		return err
	}
	jit, err := os.OpenFile(filepath.Join(jobDir, ".jit"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		os.RemoveAll(jobDir)
		return err
	}
	_, err = jit.Write([]byte(sp.JITConfig))
	closeErr := jit.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		os.RemoveAll(jobDir)
		return err
	}
	if err := s.makeJobTmp(ctx, jobDir); err != nil {
		os.RemoveAll(jobDir)
		return fmt.Errorf("job tmp: %w", err)
	}
	args := append(append([]string{}, s.Elevate...), s.runArgs(sp, jobDir)...)
	cmd := exec.Command(args[0], args[1:]...)
	if err := cmd.Start(); err != nil {
		os.RemoveAll(jobDir)
		return fmt.Errorf("systemd-run %s: %w", sp.Name, err)
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			s.Log.Debug("runner unit exited with error", "name", sp.Name, "err", err)
		}
		os.RemoveAll(jobDir)
		s.exited <- sp.Name
	}()
	return nil
}

// validName guards every destructive operation derived from a runner name:
// it must be a plain "runlight-…" identifier, never empty and never a path.
// An empty name once made Stop delete the whole jobs directory.
func validName(name string) bool {
	return strings.HasPrefix(name, "runlight-") && !strings.ContainsAny(name, `/\`) && !strings.Contains(name, "..")
}

func (s *Systemd) Stop(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !validName(name) {
		s.Log.Warn("refusing to stop runner with unsafe name", "name", name)
		return nil
	}
	args := append(append([]string{}, s.Elevate...), "systemctl", "stop", unitName(name))
	if out, err := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput(); err != nil {
		s.Log.Debug("systemctl stop", "name", name, "out", strings.TrimSpace(string(out)))
		return fmt.Errorf("stop runner %s: %w", name, err)
	}
	os.RemoveAll(filepath.Join(s.JobsDir, name))
	return nil
}

// Sweep stops leftover runlight units and removes stale job directories from
// a previous crashed run.
func (s *Systemd) Sweep(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	args := append(append([]string{}, s.Elevate...), "systemctl", "list-units", "runlight-*.service",
		"--plain", "--no-legend", "--all")
	out, err := exec.CommandContext(ctx, args[0], args[1:]...).Output()
	if err != nil {
		return fmt.Errorf("list units: %w", err)
	}
	live := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || !strings.HasPrefix(f[0], "runlight-") {
			continue
		}
		name := strings.TrimSuffix(f[0], ".service")
		if !validName(name) {
			continue
		}
		// A just-started unit may not yet have spawned Runner.Worker.
		if len(f) >= 3 && (f[2] == "active" || f[2] == "activating" || f[2] == "reloading") {
			live[name] = true
			continue
		}
		// A restart of the daemon must never kill a job that is still
		// running: leave units whose Runner.Worker is alive untouched.
		worker := filepath.Join(s.JobsDir, name, "bin", "Runner.Worker")
		workers := []string{worker}
		generations, _ := filepath.Glob(filepath.Join(s.JobsDir, name, "work-*", "bin", "Runner.Worker"))
		workers = append(workers, generations...)
		running := false
		for _, worker := range workers {
			if exec.CommandContext(ctx, "pgrep", "-f", worker).Run() == nil {
				running = true
				break
			}
		}
		if running {
			s.Log.Info("leaving running job from a previous daemon", "runner", name)
			live[name] = true
			continue
		}
		stop := append(append([]string{}, s.Elevate...), "systemctl", "stop", f[0])
		_ = exec.CommandContext(ctx, stop[0], stop[1:]...).Run()
	}
	entries, _ := os.ReadDir(s.JobsDir)
	for _, e := range entries {
		if validName(e.Name()) && !live[e.Name()] {
			os.RemoveAll(filepath.Join(s.JobsDir, e.Name()))
		}
	}
	return nil
}
