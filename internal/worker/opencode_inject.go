package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/embedded"
	"github.com/agurrrrr/shepherd/internal/envutil"
)

const (
	opencodeServerUser         = "opencode"
	opencodeServerStartTimeout = 30 * time.Second
	opencodeServerProbeTimeout = 2 * time.Second
	opencodeServerCallTimeout  = 10 * time.Second
	opencodeServerStderrLines  = 20

	// Same buffer as the embedded and claude providers.
	opencodeInjectBuffer = 16

	// opencodeAnswerInjectedPrompt is the prompt of the further run a session
	// needs when an injected prompt was added to it too late to be answered.
	opencodeAnswerInjectedPrompt = "Please respond to my previous message."
)

// execute runs the task with `opencode run` and takes the prompts injected
// through rt.InjectCh meanwhile. A session stays out of reach of anything but
// its own process, except through the storage that all opencode processes of
// a user share: a prompt injected while the run works is added there as a user
// message by a server started for the purpose, and the run reads it at its
// next step. A prompt the run can no longer read that way — it came as the
// run ended, or could not be added — is the prompt of a further run on the
// same session.
func (r *opencodeRun) execute(sheepName string, rt *RunningTask, sessionID, prompt string) (*ExecuteResult, error) {
	inject := make(chan string, opencodeInjectBuffer)
	openInjection(rt, inject)

	// The server starts with the first injected prompt and then serves the
	// task to its end. noServer is set once it cannot be used.
	serverCtx, stopServer := context.WithCancel(r.ctx)
	var (
		server   *opencodeServer
		starting <-chan *opencodeServer
		noServer bool
	)
	defer func() {
		stopServer()
		if starting != nil {
			server = <-starting
		}
		if server != nil {
			server.stop()
		}
	}()

	var unsent []string
	for {
		cmd := r.command(sessionID, prompt)
		setRunningTaskCmd(sheepName, rt, cmd)
		wait, err := r.out.start(r.ctx, cmd)
		if err != nil {
			return nil, err
		}
		ended := make(chan error, 1)
		go func() { ended <- wait() }()

		// A prompt is added to the session only after the prompt of this run,
		// and only while every prompt before it was added: both keep the order.
		working := r.out.runWorking()
		inSession := false
		added, addedAt := 0, time.Time{} // prompts added during this run, and when the newest was
		var runErr error
	run:
		for {
			select {
			case text := <-inject:
				unsent = append(unsent, r.echoInjected(text))
				if server == nil && starting == nil && !noServer {
					starting = startOpenCodeServer(serverCtx, r.projectPath, sheepName, rt)
				}
			case server = <-starting:
				starting, noServer = nil, server == nil
			case <-working:
				working, inSession = nil, true
			case runErr = <-ended:
				break run
			}
			for server != nil && inSession && len(unsent) > 0 {
				if err := server.addUserMessage(r.ctx, r.out.session(), unsent[0]); err != nil {
					log.Printf("[worker] opencode: %s's injected prompt waits for a further run: %v", sheepName, err)
					server.stop()
					server, noServer = nil, true
					break
				}
				unsent = unsent[1:]
				added, addedAt = added+1, time.Now()
			}
		}
		if runErr != nil {
			return r.result(runErr)
		}
		sessionID = r.out.session()

		for prompt = ""; prompt == ""; {
		waiting:
			for {
				select {
				case text := <-inject:
					unsent = append(unsent, r.echoInjected(text))
				default:
					break waiting
				}
			}
			if len(unsent) > 0 {
				prompt = strings.Join(unsent, "\n\n")
				unsent = nil
			} else if added > 0 && server.leftUnanswered(r.ctx, sessionID, added, addedAt) {
				prompt = opencodeAnswerInjectedPrompt
			} else if closeInjection(rt) {
				return r.result(nil)
			}
		}
	}
}

// echoInjected shows an injected prompt in the task output, as the embedded
// provider does; opencode prints no event for a user message.
func (r *opencodeRun) echoInjected(text string) string {
	r.out.emit(embedded.InjectedPromptMark + text + "\n")
	return text
}

// opencodeServer is an `opencode serve` of the task. It works on the storage
// the task's `opencode run` works on, which makes it the way into that run's
// session.
type opencodeServer struct {
	sheepName string
	task      *RunningTask
	cmd       *exec.Cmd
	url       string
	password  string
	http      *http.Client
	announced chan struct{} // closed when the server printed its address
	exited    chan struct{} // closed when the process is gone
}

// startOpenCodeServer starts the server of rt's task and delivers it once it
// answers, or nil when it cannot be used.
func startOpenCodeServer(ctx context.Context, projectPath, sheepName string, rt *RunningTask) <-chan *opencodeServer {
	started := make(chan *opencodeServer, 1)
	go func() {
		server, err := newOpenCodeServer(ctx, projectPath, sheepName, rt)
		if err != nil && ctx.Err() == nil {
			log.Printf("[worker] opencode serve unavailable, prompts injected into %s's run wait for a further run: %v", sheepName, err)
		}
		started <- server
	}()
	return started
}

func newOpenCodeServer(ctx context.Context, projectPath, sheepName string, rt *RunningTask) (*opencodeServer, error) {
	port, err := freeLoopbackPort()
	if err != nil {
		return nil, err
	}
	secret := make([]byte, 24)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	s := &opencodeServer{
		sheepName: sheepName,
		task:      rt,
		url:       "http://127.0.0.1:" + strconv.Itoa(port),
		password:  hex.EncodeToString(secret),
		http:      &http.Client{Transport: &http.Transport{DisableKeepAlives: true}},
		announced: make(chan struct{}),
		exited:    make(chan struct{}),
	}

	cmd := exec.CommandContext(ctx, config.GetOpenCodeBinary(), "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port))
	cmd.Dir = projectPath
	envutil.SetCleanEnv(cmd)
	cmd.Env = append(cmd.Env, "OPENCODE_SERVER_USERNAME="+opencodeServerUser, "OPENCODE_SERVER_PASSWORD="+s.password)
	setProcessGroup(cmd)
	cmd.Cancel = func() error {
		killProcessGroup(cmd)
		return nil
	}
	s.cmd = cmd

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	setRunningTaskHelper(sheepName, rt, cmd)
	if err := cmd.Start(); err != nil {
		setRunningTaskHelper(sheepName, rt, nil)
		return nil, err
	}

	var stderrLines []string
	var readers sync.WaitGroup
	readers.Add(2)
	go func() {
		defer readers.Done()
		announced := false
		forEachStreamLine(ctx, stdout, func(line string) {
			if !announced && strings.Contains(line, s.url) {
				announced = true
				close(s.announced)
			}
		})
	}()
	go func() {
		defer readers.Done()
		forEachStreamLine(ctx, stderr, func(line string) {
			if len(stderrLines) < opencodeServerStderrLines {
				stderrLines = append(stderrLines, line)
			}
		})
	}()
	go func() {
		// Wait closes the pipes, which ends the readers even when a process
		// the server left behind still holds the other ends.
		_ = cmd.Wait()
		readers.Wait()
		close(s.exited)
	}()

	if err := s.waitReady(ctx); err != nil {
		s.stop()
		if len(stderrLines) > 0 {
			err = fmt.Errorf("%w: %s", err, truncateStr(strings.Join(stderrLines, " | "), 300))
		}
		return nil, err
	}
	return s, nil
}

func freeLoopbackPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// waitReady waits until the server has printed its address and answers. The
// printed address is what makes the port this server's: `opencode serve` exits
// without it when another process holds the port. It also is the earliest time
// to ask: a request that connects before it is accepted and never answered
// (opencode 1.19.6).
func (s *opencodeServer) waitReady(ctx context.Context) error {
	deadline := time.NewTimer(opencodeServerStartTimeout)
	defer deadline.Stop()

	select {
	case <-s.announced:
	case <-deadline.C:
		return fmt.Errorf("opencode serve did not print its address within %v", opencodeServerStartTimeout)
	case <-s.exited:
		return errors.New("opencode serve exited")
	case <-ctx.Done():
		return ctx.Err()
	}
	for {
		ready, err := s.probe(ctx)
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-deadline.C:
			return fmt.Errorf("opencode serve did not answer within %v", opencodeServerStartTimeout)
		case <-s.exited:
			return errors.New("opencode serve exited")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// probe reports whether the server answers yet. A server that answers a caller
// without the password is an error: any local process could write into the
// user's sessions through it.
func (s *opencodeServer) probe(ctx context.Context) (bool, error) {
	anonymous, err := s.call(ctx, opencodeServerProbeTimeout, false, http.MethodGet, "/path", nil, nil)
	if err != nil {
		return false, nil
	}
	if anonymous != http.StatusUnauthorized {
		return false, fmt.Errorf("opencode serve answered %d to a request without its password", anonymous)
	}
	authorized, err := s.call(ctx, opencodeServerProbeTimeout, true, http.MethodGet, "/path", nil, nil)
	if err != nil {
		return false, nil
	}
	if authorized != http.StatusOK {
		return false, fmt.Errorf("opencode serve answered %d to a request with its password", authorized)
	}
	return true, nil
}

// addUserMessage adds text to the session as a user message without asking
// for a reply (noReply): the process that works on the session reads the
// message at its next step, and an idle session leaves it unanswered.
func (s *opencodeServer) addUserMessage(ctx context.Context, sessionID, text string) error {
	message := map[string]any{
		"noReply": true,
		"parts":   []map[string]string{{"type": "text", "text": text}},
	}
	status, err := s.call(ctx, opencodeServerCallTimeout, true, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/message", message, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("opencode serve answered %d", status)
	}
	return nil
}

// leftUnanswered reports whether the run that just ended may have left
// unanswered one of the prompts added to its session; added counts them and
// addedAt is when the newest was added. That is the case when the run ended
// without reading the prompt, or read it half: opencode stores a user message
// and then its text, and a step that reads the session in between replies
// without the text (1.19.6). So the last reply counts as an answer only if the
// step before it ended after addedAt, which puts its own read later still.
// Not being able to tell counts as unanswered, so that no prompt is lost; that
// includes a server that is gone (s is nil).
func (s *opencodeServer) leftUnanswered(ctx context.Context, sessionID string, added int, addedAt time.Time) bool {
	if s == nil {
		return true
	}
	var newest []struct {
		Info struct {
			Role string `json:"role"`
			Time struct {
				Completed float64 `json:"completed"`
			} `json:"time"`
		} `json:"info"`
	}
	// The last reply, the added prompts before it and the reply before those.
	path := "/session/" + url.PathEscape(sessionID) + "/message?limit=" + strconv.Itoa(added+2)
	status, err := s.call(ctx, opencodeServerCallTimeout, true, http.MethodGet, path, nil, &newest)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("opencode serve answered %d", status)
	}
	if err != nil {
		log.Printf("[worker] opencode: cannot tell whether the injected prompt was answered, asking for an answer: %v", err)
		return true
	}
	last := len(newest) - 1
	if last < 0 || newest[last].Info.Role != "assistant" {
		return true
	}
	for i := last - 1; i >= 0; i-- {
		if before := newest[i].Info; before.Role == "assistant" {
			return int64(before.Time.Completed) <= addedAt.UnixMilli()
		}
	}
	return true
}

// call sends one request and returns the status of the answer. The body of a
// 200 answer is decoded into out when out is not nil.
func (s *opencodeServer) call(ctx context.Context, timeout time.Duration, authorized bool, method, path string, in, out any) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.url+path, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authorized {
		req.SetBasicAuth(opencodeServerUser, s.password)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return 0, err
		}
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// stop kills the server with the processes of its group, waits until it is
// gone and takes it out of its task's registry entry: a stop of the task must
// not signal a process group id that is free for reuse.
func (s *opencodeServer) stop() {
	killProcessGroup(s.cmd)
	<-s.exited
	setRunningTaskHelper(s.sheepName, s.task, nil)
}
