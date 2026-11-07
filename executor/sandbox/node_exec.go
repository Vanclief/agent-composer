package sandbox

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"

	"github.com/vanclief/agent-composer/executor"
	"github.com/vanclief/ez"
)

var _ executor.TerminalExecutor = (*NodeExecutor)(nil)

// NodeExecutor runs programs in one sandbox on a node, each through
// msb exec in its own ssh session. It holds no live handle: Detach is a
// no-op and the sandbox keeps running either way.
type NodeExecutor struct {
	node *Node
	name string
}

// Detach releases nothing: there is no handle to release.
func (e *NodeExecutor) Detach(ctx context.Context) error {
	return nil
}

// Run runs cmd to completion as the sandbox user, with cmd.Stdin piped
// through the session. The exit status is the command's; ssh's own
// status is an error.
func (e *NodeExecutor) Run(ctx context.Context, cmd executor.Command) (*executor.Result, error) {
	stdout, stderr, exit, err := e.node.run(ctx, msbCommand(execArgs(e.name, cmd)), cmd.Stdin)
	if err != nil {
		return nil, ez.Wrap(err)
	}

	return &executor.Result{Stdout: stdout, Stderr: stderr, ExitCode: exit}, nil
}

// execArgs is the msb argv running cmd to completion in the sandbox
// called name, without a tty, with stdin only when cmd has input.
func execArgs(name string, cmd executor.Command) []string {
	args := []string{"exec", "--no-tty"}
	if cmd.Dir != "" {
		args = append(args, "-w", cmd.Dir)
	}
	if cmd.User != "" {
		args = append(args, "-u", cmd.User)
	}
	for _, k := range sortedKeys(cmd.Env) {
		args = append(args, "-e", k+"="+cmd.Env[k])
	}
	if cmd.Stdin == nil {
		args = append(args, "--no-stdin")
	}
	args = append(args, name, "--", cmd.Name)

	return append(args, cmd.Args...)
}

// terminalArgs is the msb argv starting cmd as a detached tty job in the
// sandbox called name, with TERM set unless cmd sets it.
func terminalArgs(name string, cmd executor.Command) []string {
	env := map[string]string{"TERM": "xterm-256color"}
	for k, v := range cmd.Env {
		env[k] = v
	}

	args := []string{"exec", "--detach", "--tty"}
	if cmd.Dir != "" {
		args = append(args, "-w", cmd.Dir)
	}
	for _, k := range sortedKeys(env) {
		args = append(args, "-e", k+"="+env[k])
	}
	args = append(args, name, "--", cmd.Name)

	return append(args, cmd.Args...)
}

// LookPath reports whether name is a command in the sandbox user's PATH.
func (e *NodeExecutor) LookPath(ctx context.Context, name string) error {
	res, err := e.Run(ctx, executor.Command{Name: "sh", Args: []string{"-c", `command -v "$1"`, "sh", name}})
	if err != nil {
		return ez.Wrap(err)
	}
	if res.ExitCode != 0 {
		return ez.New(ez.ENOTFOUND, name+" is not in PATH in the sandbox", nil)
	}
	return nil
}

// WriteFile writes data to path as the sandbox user.
func (e *NodeExecutor) WriteFile(ctx context.Context, path string, data []byte) error {
	res, err := e.Run(ctx, executor.Command{Name: "sh", Args: []string{"-c", `cat > "$1"`, "sh", path}, Stdin: data})
	if err != nil {
		return ez.Wrap(err)
	}
	if res.ExitCode != 0 {
		return ez.New(ez.EINTERNAL, "cannot write "+path+": "+string(res.Stderr), nil)
	}
	return nil
}

// ReadFile reads path as the sandbox user.
func (e *NodeExecutor) ReadFile(ctx context.Context, path string) ([]byte, error) {
	res, err := e.Run(ctx, executor.Command{Name: "cat", Args: []string{path}})
	if err != nil {
		return nil, ez.Wrap(err)
	}
	if res.ExitCode != 0 {
		code := ez.EINTERNAL
		if strings.Contains(string(res.Stderr), "No such file") {
			code = ez.ENOTFOUND
		}
		return nil, ez.New(code, "cannot read "+path+": "+strings.TrimSpace(string(res.Stderr)), nil)
	}
	return res.Stdout, nil
}

// RemoveFile removes path as the sandbox user.
func (e *NodeExecutor) RemoveFile(ctx context.Context, path string) error {
	res, err := e.Run(ctx, executor.Command{Name: "rm", Args: []string{"-f", path}})
	if err != nil {
		return ez.Wrap(err)
	}
	if res.ExitCode != 0 {
		return ez.New(ez.EINTERNAL, "cannot remove "+path+": "+string(res.Stderr), nil)
	}
	return nil
}

// TempDir is the guest's /tmp.
func (e *NodeExecutor) TempDir() string {
	return "/tmp"
}

// StartTerminal starts cmd as a detached TTY job on the node's msb, which
// prints the job id.
func (e *NodeExecutor) StartTerminal(ctx context.Context, cmd executor.Command) (*executor.Terminal, error) {
	stdout, err := e.node.msb(ctx, nil, terminalArgs(e.name, cmd)...)
	if err != nil {
		return nil, ez.New(ez.EINTERNAL, "cannot start terminal "+cmd.Name+": "+ez.ErrorMessage(err), err)
	}

	id := strings.TrimSpace(string(stdout))
	if id == "" {
		return nil, ez.New(ez.EINTERNAL, "msb exec --detach printed no job id for "+cmd.Name, nil)
	}

	return &executor.Terminal{ID: id, Command: append([]string{cmd.Name}, cmd.Args...), Running: true}, nil
}

// ListTerminals lists the sandbox's jobs as msb reports them.
func (e *NodeExecutor) ListTerminals(ctx context.Context) ([]executor.Terminal, error) {
	stdout, err := e.node.msb(ctx, nil, "jobs", e.name, "--format", "json")
	if err != nil {
		return nil, ez.New(ez.EINTERNAL, "cannot list jobs: "+ez.ErrorMessage(err), err)
	}

	entries, err := jsonEntries(stdout, "jobs", "items")
	if err != nil {
		return nil, ez.New(ez.EINTERNAL, "cannot read the job list of sandbox "+e.name, err)
	}

	terminals := []executor.Terminal{}
	for _, entry := range entries {
		terminals = append(terminals, executor.Terminal{
			ID:      jsonString(entry, "id", "job_id"),
			Command: strings.Fields(jsonString(entry, "command")),
			Running: jsonString(entry, "state", "status") == "running",
		})
	}

	return terminals, nil
}

// AttachTerminal attaches to job id through msb attach in a session with a
// remote tty. replayBytes is ignored: msb attach shows what it shows.
func (e *NodeExecutor) AttachTerminal(ctx context.Context, id string, replayBytes int) (executor.TerminalStream, error) {
	remote := msbCommand([]string{"attach", e.name, "--job", id})

	ctx, cancel := context.WithCancel(ctx)
	cmd := e.node.ssh(ctx, []string{"-tt"}, remote)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, ez.New(ez.EINTERNAL, "cannot attach to job "+id, err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, ez.New(ez.EINTERNAL, "cannot attach to job "+id, err)
	}
	cmd.Stderr = nil

	err = cmd.Start()
	if err != nil {
		cancel()
		return nil, ez.New(ez.EINTERNAL, "cannot attach to job "+id, err)
	}

	return &nodeTerminal{id: id, cmd: cmd, cancel: cancel, stdin: stdin, stdout: stdout}, nil
}

// nodeTerminal is one attachment: the ssh session running msb attach.
type nodeTerminal struct {
	id     string
	cmd    *exec.Cmd
	cancel context.CancelFunc
	stdin  io.WriteCloser
	stdout io.ReadCloser

	closeOnce sync.Once
}

// Recv returns the next chunk of output and io.EOF once the session ends.
func (t *nodeTerminal) Recv(ctx context.Context) ([]byte, error) {
	buf := make([]byte, 32*1024)

	n, err := t.stdout.Read(buf)
	if n > 0 {
		return buf[:n], nil
	}
	if errors.Is(err, io.EOF) || err != nil {
		return nil, io.EOF
	}

	return nil, nil
}

func (t *nodeTerminal) Write(ctx context.Context, data []byte) error {
	_, err := t.stdin.Write(data)
	if err != nil {
		return ez.New(ez.EINTERNAL, "cannot write to terminal "+t.id, err)
	}
	return nil
}

// Resize is not carried over the session: the remote tty keeps its size.
func (t *nodeTerminal) Resize(ctx context.Context, rows uint16, cols uint16) error {
	return nil
}

// Close ends the session. The job keeps running.
func (t *nodeTerminal) Close() error {
	t.closeOnce.Do(func() {
		_ = t.stdin.Close()
		t.cancel()
		_ = t.cmd.Wait()
	})

	return nil
}
