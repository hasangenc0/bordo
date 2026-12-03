package mcpclient

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const stderrLines = 20

// ring keeps the last lines a process wrote to stderr.
type ring struct {
	mu      sync.Mutex
	lines   []string
	partial string
}

func (r *ring) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.partial + string(p)
	parts := strings.Split(s, "\n")
	r.partial = parts[len(parts)-1]
	if len(r.partial) > 4096 {
		r.partial = r.partial[len(r.partial)-4096:]
	}
	for _, l := range parts[:len(parts)-1] {
		if l = strings.TrimRight(l, "\r"); l != "" {
			r.lines = append(r.lines, l)
		}
	}
	if len(r.lines) > stderrLines {
		r.lines = r.lines[len(r.lines)-stderrLines:]
	}
	return len(p), nil
}

func (r *ring) last() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]string(nil), r.lines...)
	if r.partial != "" {
		out = append(out, r.partial)
	}
	return out
}

// stdioTransport talks to a child process: one JSON message per line on stdin and stdout.
type stdioTransport struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	wmu     sync.Mutex
	exited  chan struct{}
	closing atomic.Bool
}

// startStdio launches the server. The child's environment is exactly cfg.Env plus PATH and HOME
// (so npx, uvx and the like can run), never the agent's own secrets.
func startStdio(cfg ServerConfig, stderr io.Writer, handler func([]byte), onExit func(error)) (*stdioTransport, error) {
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Dir = cfg.Cwd
	env := []string{}
	for _, k := range []string{"PATH", "HOME"} {
		if _, overridden := cfg.Env[k]; !overridden {
			if v := os.Getenv(k); v != "" {
				env = append(env, k+"="+v)
			}
		}
	}
	for k, v := range cfg.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	t := &stdioTransport{cmd: cmd, stdin: stdin, exited: make(chan struct{})}
	go func() {
		r := bufio.NewReaderSize(stdout, 64<<10)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				handler(line)
			}
			if err != nil {
				break
			}
		}
		werr := cmd.Wait()
		close(t.exited)
		if t.closing.Load() {
			onExit(errClosed)
			return
		}
		if werr == nil {
			werr = errors.New("server exited")
		}
		onExit(werr)
	}()
	return t, nil
}

func (t *stdioTransport) inlineResponse() bool { return false }

func (t *stdioTransport) send(_ context.Context, msg []byte) error {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	select {
	case <-t.exited:
		return errors.New("server process has exited")
	default:
	}
	_, err := t.stdin.Write(append(append([]byte(nil), msg...), '\n'))
	return err
}

func (t *stdioTransport) close() {
	t.closing.Store(true)
	_ = t.stdin.Close()
	select {
	case <-t.exited:
	case <-time.After(2 * time.Second):
		_ = t.cmd.Process.Kill()
		<-t.exited
	}
}
