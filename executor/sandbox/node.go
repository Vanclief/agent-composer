package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	"github.com/vanclief/ez"
)

// Node is a compute node: a host reached over ssh that runs msb
// (docs/decisions/0019-a-compute-node-is-an-ssh-host.md). Every call runs
// msb there in a non-interactive ssh session; the only daemon is agc on
// this host. Secret values reach the node's msb through the session's
// stdin, never its command line, so they are in no process list or log.
type Node struct {
	// Name is the node's name in the config file.
	Name string
	// Host is the ssh destination as ssh takes it: host, user@host, or an
	// alias from ~/.ssh/config.
	Host string

	mu   sync.Mutex
	home string
}

// remotePath is where the node keeps msb: the two places microsandbox
// installs it, ahead of the login PATH ssh gives a command.
const remotePath = `"$HOME/.local/bin:$HOME/.microsandbox/bin:$PATH"`

// sshExit is ssh's own exit status, for a session that never ran.
const sshExit = 255

// sshOptions are the options every session uses: never prompt, no tty,
// notice a dead link within a minute.
var sshOptions = []string{
	"-o", "BatchMode=yes",
	"-o", "ConnectTimeout=15",
	"-o", "ServerAliveInterval=15",
	"-o", "ServerAliveCountMax=3",
}

// ssh builds the ssh command for one session on the node running the
// remote shell command line remote (none when empty), with options
// before the host.
func (n *Node) ssh(ctx context.Context, options []string, remote string) *exec.Cmd {
	args := append([]string{}, sshOptions...)
	args = append(args, options...)
	args = append(args, n.Host)
	if remote != "" {
		args = append(args, remote)
	}

	return exec.CommandContext(ctx, "ssh", args...)
}

// quote quotes s for a POSIX shell.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// quoteAll quotes every argument and joins them with spaces.
func quoteAll(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, quote(arg))
	}

	return strings.Join(quoted, " ")
}

// msbCommand is the remote command line running msb with args.
func msbCommand(args []string) string {
	return "PATH=" + remotePath + " msb " + quoteAll(args)
}

// msbWithSecrets is msbCommand behind a shell that first exports every
// NAME=value line of its stdin, so secret values travel in the session's
// input: msb reads them from its environment and stores a reference, as
// the local runtime does (ADR 0004).
func msbWithSecrets(args []string) string {
	script := `while IFS= read -r line; do export "$line"; done; exec env PATH=` + remotePath + ` msb "$@"`

	return "sh -c " + quote(script) + " msb " + quoteAll(args)
}

// secretLines is the stdin of msbWithSecrets.
func secretLines(secrets []Secret) []byte {
	var b bytes.Buffer
	for _, secret := range secrets {
		b.WriteString(secret.Name + "=" + secret.Value + "\n")
	}

	return b.Bytes()
}

// run runs the remote command line on the node with stdin as input and
// returns its output and exit status. A session ssh could not open is an
// error; a remote command that exits non-zero is not.
func (n *Node) run(ctx context.Context, remote string, stdin []byte) (stdout []byte, stderr []byte, exit int, err error) {
	cmd := n.ssh(ctx, []string{"-T"}, remote)
	cmd.Stdin = bytes.NewReader(stdin)

	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut

	err = cmd.Run()

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exit = exitErr.ExitCode()
		if exit == sshExit {
			return nil, nil, exit, ez.New(ez.EUNAVAILABLE, "cannot reach node "+n.Name+": "+tail(errOut.String()), nil)
		}

		return out.Bytes(), errOut.Bytes(), exit, nil
	}

	if err != nil {
		return nil, nil, 0, ez.New(ez.EINTERNAL, "cannot run ssh for node "+n.Name, err)
	}

	return out.Bytes(), errOut.Bytes(), 0, nil
}

// msb runs msb with args on the node and fails on a non-zero exit with
// msb's stderr as the message.
func (n *Node) msb(ctx context.Context, secrets []Secret, args ...string) ([]byte, error) {
	remote := msbCommand(args)
	var stdin []byte
	if len(secrets) > 0 {
		remote = msbWithSecrets(args)
		stdin = secretLines(secrets)
	}

	stdout, stderr, exit, err := n.run(ctx, remote, stdin)
	if err != nil {
		return nil, ez.Wrap(err)
	}

	if exit != 0 {
		message := tail(string(stderr))
		if message == "" {
			message = fmt.Sprintf("msb %s failed on node %s with exit code %d", args[0], n.Name, exit)
		}

		return nil, ez.New(ez.EINTERNAL, message, nil)
	}

	return stdout, nil
}

// tail is the trimmed last 2000 bytes of s.
func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 2000 {
		s = "..." + s[len(s)-2000:]
	}

	return s
}

// Home is the node's home directory, read once.
func (n *Node) Home(ctx context.Context) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.home != "" {
		return n.home, nil
	}

	stdout, stderr, exit, err := n.run(ctx, `printf %s "$HOME"`, nil)
	if err != nil {
		return "", ez.Wrap(err)
	}

	home := strings.TrimSpace(string(stdout))
	if exit != 0 || home == "" {
		return "", ez.New(ez.EINTERNAL, "cannot read the home directory of node "+n.Name+": "+tail(string(stderr)), nil)
	}

	n.home = home

	return home, nil
}

// Create creates and boots a detached sandbox from spec on the node, then
// connects to it. The spec's VsockPath is a path on the node.
func (n *Node) Create(ctx context.Context, spec Spec) (*NodeExecutor, error) {
	err := spec.validate(maxCPUs)
	if err != nil {
		return nil, ez.Wrap(err)
	}

	_, err = n.msb(ctx, spec.Secrets, createArgs(spec)...)
	if err != nil {
		return nil, ez.Wrap(err)
	}

	return &NodeExecutor{node: n, name: spec.Name}, nil
}

// Connect returns an executor for a running sandbox on the node.
func (n *Node) Connect(ctx context.Context, name string) (*NodeExecutor, error) {
	status, err := n.Status(ctx, name)
	if err != nil {
		return nil, ez.Wrap(err)
	}

	if status != "running" {
		return nil, ez.New(ez.EUNAVAILABLE, "sandbox "+name+" is "+status+", start it first", nil)
	}

	return &NodeExecutor{node: n, name: name}, nil
}

// Start boots a stopped sandbox on the node with the secrets it was
// created with.
func (n *Node) Start(ctx context.Context, name string, secrets []Secret) error {
	_, err := n.msb(ctx, secrets, "start", name)
	if err != nil {
		return ez.Wrap(err)
	}

	return nil
}

// Stop shuts the sandbox down and keeps its disk.
func (n *Node) Stop(ctx context.Context, name string) error {
	_, err := n.msb(ctx, nil, "stop", name)
	if err != nil {
		return ez.Wrap(err)
	}

	return nil
}

// Remove deletes a stopped sandbox and its disk. Volumes remain.
func (n *Node) Remove(ctx context.Context, name string) error {
	_, err := n.msb(ctx, nil, "rm", name)
	if err != nil {
		return ez.Wrap(err)
	}

	return nil
}

// Status returns msb's status word for the sandbox, ENOTFOUND when the
// node has no sandbox of that name.
func (n *Node) Status(ctx context.Context, name string) (string, error) {
	infos, err := n.List(ctx)
	if err != nil {
		return "", ez.Wrap(err)
	}

	for _, info := range infos {
		if info.Name == name {
			return info.Status, nil
		}
	}

	return "", ez.New(ez.ENOTFOUND, "node "+n.Name+" has no sandbox "+name, nil)
}

// List returns every sandbox on the node.
func (n *Node) List(ctx context.Context) ([]Info, error) {
	stdout, err := n.msb(ctx, nil, "ps", "--all", "--format", "json")
	if err != nil {
		return nil, ez.Wrap(err)
	}

	infos, err := parseInfos(stdout)
	if err != nil {
		return nil, ez.New(ez.EINTERNAL, "cannot read the sandbox list of node "+n.Name, err)
	}

	return infos, nil
}

// parseInfos reads msb's JSON sandbox list: an array of objects, or an
// object holding one under sandboxes or items. Each entry's name, image
// and status (or state) are read; other fields are ignored.
func parseInfos(data []byte) ([]Info, error) {
	entries, err := jsonEntries(data, "sandboxes", "items")
	if err != nil {
		return nil, err
	}

	infos := []Info{}
	for _, entry := range entries {
		info := Info{Name: jsonString(entry, "name"), Image: jsonString(entry, "image"), Status: strings.ToLower(jsonString(entry, "status", "state"))}
		if info.Name == "" {
			return nil, errors.New("an entry has no name")
		}

		infos = append(infos, info)
	}

	return infos, nil
}

// jsonEntries decodes data as an array of objects, or as an object whose
// first present key among keys holds one.
func jsonEntries(data []byte, keys ...string) ([]map[string]any, error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, nil
	}

	var entries []map[string]any

	err := json.Unmarshal(data, &entries)
	if err == nil {
		return entries, nil
	}

	var object map[string]json.RawMessage

	err = json.Unmarshal(data, &object)
	if err != nil {
		return nil, err
	}

	for _, key := range keys {
		raw, ok := object[key]
		if !ok {
			continue
		}

		err = json.Unmarshal(raw, &entries)
		if err != nil {
			return nil, err
		}

		return entries, nil
	}

	return nil, errors.New("no " + strings.Join(keys, " or ") + " list in the output")
}

// jsonString is the first of keys present in entry, as a string. A value
// that is an object with a lower-cased name (a status with details) or a
// list of strings (a command) is flattened.
func jsonString(entry map[string]any, keys ...string) string {
	for _, key := range keys {
		value, ok := entry[key]
		if !ok || value == nil {
			continue
		}

		switch v := value.(type) {
		case string:
			return v
		case []any:
			parts := []string{}
			for _, part := range v {
				s, ok := part.(string)
				if ok {
					parts = append(parts, s)
				}
			}
			return strings.Join(parts, " ")
		case map[string]any:
			for k := range v {
				return strings.ToLower(k)
			}
		default:
			return fmt.Sprint(v)
		}
	}

	return ""
}
