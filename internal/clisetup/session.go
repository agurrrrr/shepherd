package clisetup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/agurrrrr/shepherd/internal/envutil"
)

const (
	KindInstall = "install"
	KindLogin   = "login"

	// sessionTimeout stops a forgotten install or login.
	sessionTimeout = 20 * time.Minute
	// keepFinished is how long the output of a finished session stays readable.
	keepFinished = 10 * time.Minute
	// maxBuffer bounds the output kept per session.
	maxBuffer = 512 * 1024
)

var (
	ErrBusy     = errors.New("an install or login for this provider is already running")
	ErrNotFound = errors.New("the session does not exist any more")
	ErrMethod   = errors.New("unknown login method")
	ErrMissing  = errors.New("the CLI is not installed")
	ErrEnded    = errors.New("the session has ended")
)

// OnDone is called after a session ended by itself or was stopped.
var OnDone func(provider string)

// Info is the public description of a session.
type Info struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// Output is one piece of a session's output.
type Output struct {
	Data []byte // raw terminal bytes
	Next int64  // offset for the next read
	// Reset: older output was dropped; clear the screen before drawing Data.
	Reset    bool
	Done     bool
	ExitCode int
	Stopped  bool   // ended by the user or by the time limit
	Error    string // why it could not finish normally
}

type session struct {
	id, provider, kind string

	input  io.WriteCloser // nil: the command reads no input
	resize func(cols, rows uint16) error
	cmd    *exec.Cmd

	mu       sync.Mutex
	buf      []byte
	base     int64         // offset of buf[0]
	changed  chan struct{} // closed and replaced on every change
	done     bool
	stopped  bool
	exitCode int
	err      string
}

var (
	mu       sync.Mutex
	sessions = map[string]*session{} // provider → newest session
)

func active(provider string) *Info {
	mu.Lock()
	s := sessions[provider]
	mu.Unlock()
	if s == nil || s.isDone() {
		return nil
	}
	return &Info{ID: s.id, Kind: s.kind}
}

// StartInstall runs the official installer of provider.
func StartInstall(provider string) (*Info, error) {
	command := installCommand(specs[provider])
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", command)
	} else {
		// pipefail: a failed download must not look like a finished install.
		cmd = exec.Command("bash", "-o", "pipefail", "-c", command)
	}
	// No terminal: installers then ask nothing.
	return start(provider, KindInstall, cmd, false)
}

// StartLogin runs the CLI's own login.
func StartLogin(provider, methodID string) (*Info, error) {
	sp := specs[provider]
	for _, m := range usableMethods(sp) {
		if m.ID != methodID {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), statusTimeout)
		defer cancel()
		path, ok := installedPath(ctx, sp)
		if !ok {
			return nil, ErrMissing
		}
		return start(provider, KindLogin, exec.Command(path, m.Args...), hasTerminal)
	}
	return nil, ErrMethod
}

func start(provider, kind string, cmd *exec.Cmd, terminal bool) (*Info, error) {
	cmd.Dir = workDir()
	envutil.SetCleanEnv(cmd)
	cmd.Env = append(cmd.Env, "TERM=xterm-256color")
	if runtime.GOOS != "windows" {
		// The user opens the login page in their own browser, which can be on
		// another computer. Do not open one next to the daemon.
		cmd.Env = append(cmd.Env, "BROWSER=true")
	}
	if os.Getenv("LANG") == "" && os.Getenv("LC_ALL") == "" {
		cmd.Env = append(cmd.Env, "LANG=C.UTF-8")
	}

	id := make([]byte, 12)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	s := &session{
		id: hex.EncodeToString(id), provider: provider, kind: kind,
		cmd: cmd, changed: make(chan struct{}),
	}

	mu.Lock()
	defer mu.Unlock()
	if old := sessions[provider]; old != nil && !old.isDone() {
		return nil, ErrBusy
	}
	var readDone <-chan struct{}
	var cleanup func()
	if terminal {
		pt, err := startTerminal(cmd)
		if err != nil {
			return nil, err
		}
		s.input, s.resize = pt, pt.resize
		copied := make(chan struct{})
		go func() {
			defer close(copied)
			_, _ = io.Copy(s, pt)
		}()
		readDone, cleanup = copied, func() { _ = pt.Close() }
	} else {
		cmd.Stdout, cmd.Stderr = s, s
		// A background process can keep the pipe open after the command ended.
		cmd.WaitDelay = 2 * time.Second
		detach(cmd)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
	}
	sessions[provider] = s

	timer := time.AfterFunc(sessionTimeout, func() { s.stop("time limit reached") })
	go func() {
		err := cmd.Wait()
		timer.Stop()
		if readDone != nil {
			// Let the reader collect the last output, then close the terminal.
			select {
			case <-readDone:
			case <-time.After(time.Second):
			}
			cleanup()
		}
		s.finish(err)
		if OnDone != nil {
			OnDone(provider)
		}
		time.AfterFunc(keepFinished, func() {
			mu.Lock()
			defer mu.Unlock()
			if sessions[provider] == s {
				delete(sessions, provider)
			}
		})
	}()
	return &Info{ID: s.id, Kind: kind}, nil
}

func find(id string) (*session, error) {
	mu.Lock()
	defer mu.Unlock()
	for _, s := range sessions {
		if s.id == id {
			return s, nil
		}
	}
	return nil, ErrNotFound
}

// Read returns the output from offset on. It waits up to wait for new output.
func Read(id string, offset int64, wait time.Duration) (Output, error) {
	s, err := find(id)
	if err != nil {
		return Output{}, err
	}
	timeout := time.After(wait)
	for {
		s.mu.Lock()
		end := s.base + int64(len(s.buf))
		out := Output{Next: end, Done: s.done, ExitCode: s.exitCode, Stopped: s.stopped, Error: s.err}
		if offset < s.base || offset > end {
			out.Reset = true
			offset = s.base
		}
		out.Data = append([]byte(nil), s.buf[offset-s.base:]...)
		changed := s.changed
		s.mu.Unlock()
		if len(out.Data) > 0 || out.Done || out.Reset {
			return out, nil
		}
		select {
		case <-changed:
		case <-timeout:
			return out, nil
		}
	}
}

// Input sends keystrokes to a login.
func Input(id string, data []byte) error {
	s, err := find(id)
	if err != nil {
		return err
	}
	if s.isDone() || s.input == nil {
		return ErrEnded
	}
	_, err = s.input.Write(data)
	return err
}

// Resize changes the terminal size of a login.
func Resize(id string, cols, rows uint16) error {
	s, err := find(id)
	if err != nil {
		return err
	}
	if s.resize == nil || s.isDone() || cols == 0 || rows == 0 {
		return nil
	}
	return s.resize(cols, rows)
}

// Stop ends a session.
func Stop(id string) error {
	s, err := find(id)
	if err != nil {
		return err
	}
	s.stop("")
	return nil
}

// StopAll ends every running session. The daemon calls it when it shuts down.
func StopAll() {
	mu.Lock()
	all := make([]*session, 0, len(sessions))
	for _, s := range sessions {
		all = append(all, s)
	}
	mu.Unlock()
	for _, s := range all {
		s.stop("the daemon is shutting down")
	}
}

// Write collects output. It implements io.Writer for the child process.
func (s *session) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf = append(s.buf, p...)
	if over := len(s.buf) - maxBuffer; over > 0 {
		// Drop an extra quarter so that this copy does not run on every write.
		over += maxBuffer / 4
		s.buf = append([]byte(nil), s.buf[over:]...)
		s.base += int64(over)
	}
	s.notify()
	return len(p), nil
}

// notify wakes up waiting readers. The caller holds s.mu.
func (s *session) notify() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *session) isDone() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

func (s *session) stop(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return
	}
	s.stopped = true
	if s.err == "" {
		s.err = reason
	}
	killTree(s.cmd)
}

func (s *session) finish(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	s.exitCode = s.cmd.ProcessState.ExitCode()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) && !errors.Is(err, exec.ErrWaitDelay) && s.err == "" {
		s.err = err.Error()
	}
	s.notify()
}

func sorted(names []string) []string {
	sort.Strings(names)
	return names
}
