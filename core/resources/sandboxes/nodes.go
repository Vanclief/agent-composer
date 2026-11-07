package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/vanclief/ez"

	"github.com/vanclief/agent-composer/executor/sandbox"
	taskmodels "github.com/vanclief/agent-composer/models/task"
)

// Node is one compute node as configured: this host when Host is empty,
// else a host reached over ssh that runs msb (ADR 0019).
type Node struct {
	Name string
	Host string
	// Max is how many live sandboxes the node holds; 0 is no limit.
	Max int
}

// node is a configured node with the runtime that drives it. A sandbox
// row's node column names one; the empty name is this host.
type node struct {
	name string
	max  int
	rt   Runtime
	// remote is the ssh host, nil for this host.
	remote *sandbox.Node
}

// SetNodes configures the compute nodes, in order of preference, and
// mirrorDir, where remote volumes are copied to be read. Without nodes
// this host runs every sandbox. Call it before the API is used.
func (api *API) SetNodes(nodes []Node, mirrorDir string) {
	api.mu.Lock()
	defer api.mu.Unlock()

	api.nodes = nil
	api.mirrorDir = mirrorDir

	for _, entry := range nodes {
		n := &node{name: entry.Name, max: entry.Max, rt: api.rt}
		if entry.Host != "" {
			n.remote = &sandbox.Node{Name: entry.Name, Host: entry.Host}
			n.rt = nodeRuntime{n.remote}
		}

		api.nodes = append(api.nodes, n)
	}
}

// local is this host as a node: what rows with no node run on.
func (api *API) local() *node {
	return &node{rt: api.rt}
}

// nodeOf is the node the sandbox runs on. A node no longer configured
// cannot be driven.
func (api *API) nodeOf(record *taskmodels.Sandbox) (*node, error) {
	if record.Node == "" {
		return api.local(), nil
	}

	api.mu.Lock()
	defer api.mu.Unlock()

	for _, n := range api.nodes {
		if n.name == record.Node {
			return n, nil
		}
	}

	return nil, ez.New(ez.EUNAVAILABLE, "sandbox "+record.Name+" runs on node "+record.Node+", which is not in the config file", nil)
}

// runtimeOf is the runtime of the sandbox's node.
func (api *API) runtimeOf(record *taskmodels.Sandbox) (Runtime, error) {
	n, err := api.nodeOf(record)
	if err != nil {
		return nil, ez.Wrap(err)
	}

	return n.rt, nil
}

// place picks the node for a new sandbox: the first configured node with
// room, counting its live sandboxes (allocated and not stopped). With no
// nodes configured, this host.
func (api *API) place(ctx context.Context) (*node, error) {
	api.mu.Lock()
	nodes := append([]*node{}, api.nodes...)
	api.mu.Unlock()

	if len(nodes) == 0 {
		return api.local(), nil
	}

	full := []string{}
	for _, n := range nodes {
		if n.max == 0 {
			return n, nil
		}

		live, err := taskmodels.CountLiveSandboxes(ctx, api.db, n.name)
		if err != nil {
			return nil, ez.Wrap(err)
		}

		if live < n.max {
			return n, nil
		}

		full = append(full, fmt.Sprintf("%s %d/%d", n.name, live, n.max))
	}

	return nil, ez.New(ez.EUNAVAILABLE, "every node is full: "+strings.Join(full, ", "), nil)
}

// homeNode is the node for an agent's home: the one holding the agent's
// volume, full or not, so a later home reads the sessions of the earlier
// ones (ADR 0016 item 5); with no volume yet, placed like a task's. A
// volume on this host when this host is not a configured node cannot be
// honored and is refused rather than silently started over elsewhere.
func (api *API) homeNode(ctx context.Context, volume string) (*node, error) {
	n, err := api.nodeHolding(ctx, volume)
	if err != nil {
		return nil, ez.Wrap(err)
	}

	if n == nil {
		return api.place(ctx)
	}

	if n.remote == nil && n.name == "" && len(api.nodes) > 0 {
		return nil, ez.New(ez.EUNAVAILABLE, "volume "+volume+" is on this host, which is not in sandboxes.nodes", nil)
	}

	return n, nil
}

// nodeHolding finds the node whose host has the named volume: this host
// first, then the remote nodes in order. nil when none has it.
func (api *API) nodeHolding(ctx context.Context, volume string) (*node, error) {
	_, err := os.Stat(filepath.Join(api.volumeRoot, volume))
	if err == nil {
		return api.localNode(), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, ez.New(ez.EINTERNAL, "cannot read volume "+volume, err)
	}

	api.mu.Lock()
	nodes := append([]*node{}, api.nodes...)
	api.mu.Unlock()

	for _, n := range nodes {
		if n.remote == nil {
			continue
		}

		exists, err := n.remote.VolumeExists(ctx, volume)
		if err != nil {
			return nil, ez.Wrap(err)
		}

		if exists {
			return n, nil
		}
	}

	return nil, nil
}

// localNode is the configured node for this host when there is one, so a
// home pinned to a local volume is placed on it by name, else local.
func (api *API) localNode() *node {
	api.mu.Lock()
	defer api.mu.Unlock()

	for _, n := range api.nodes {
		if n.remote == nil {
			return n
		}
	}

	return api.local()
}

// volumeExists reports whether the named volume is on any node.
func (api *API) volumeExists(ctx context.Context, volume string) (bool, error) {
	n, err := api.nodeHolding(ctx, volume)
	if err != nil {
		return false, ez.Wrap(err)
	}

	return n != nil, nil
}

// volumeDir is a directory on this host holding the named volume's
// transcript files: the volume itself when it is here, else a copy
// pulled from the node that has it (<mirrorDir>/<node>/<volume>),
// refreshed on every call. ENOTFOUND when no node has it.
func (api *API) volumeDir(ctx context.Context, volume string) (string, error) {
	n, err := api.nodeHolding(ctx, volume)
	if err != nil {
		return "", ez.Wrap(err)
	}

	if n == nil {
		return "", ez.New(ez.ENOTFOUND, "volume "+volume+" is on no node", nil)
	}

	if n.remote == nil {
		return filepath.Join(api.volumeRoot, volume), nil
	}

	dir := filepath.Join(api.mirrorDir, n.name, volume)

	err = n.remote.PullVolume(ctx, volume, dir)
	if err != nil {
		return "", ez.Wrap(err)
	}

	return dir, nil
}

// vsockPath is the host path the VM's vsock route dials: the sandbox's
// socket here, or its forwarded twin on the node.
func (api *API) vsockPath(ctx context.Context, n *node, name string) (string, error) {
	if n.remote == nil {
		return api.socketPath(name), nil
	}

	dir, err := n.remote.SocketDir(ctx)
	if err != nil {
		return "", ez.Wrap(err)
	}

	return path.Join(dir, name+".sock"), nil
}

// nodeRuntime is the Runtime of a remote node.
type nodeRuntime struct {
	n *sandbox.Node
}

var _ Runtime = nodeRuntime{}

func (r nodeRuntime) Create(ctx context.Context, spec sandbox.Spec) (Sandbox, error) {
	sb, err := r.n.Create(ctx, spec)
	if err != nil {
		return nil, ez.Wrap(err)
	}

	return sb, nil
}

func (r nodeRuntime) Connect(ctx context.Context, name string) (Sandbox, error) {
	sb, err := r.n.Connect(ctx, name)
	if err != nil {
		return nil, ez.Wrap(err)
	}

	return sb, nil
}

func (r nodeRuntime) Start(ctx context.Context, name string, secrets []sandbox.Secret) error {
	return r.n.Start(ctx, name, secrets)
}

func (r nodeRuntime) Stop(ctx context.Context, name string) error {
	return r.n.Stop(ctx, name)
}

func (r nodeRuntime) Remove(ctx context.Context, name string) error {
	return r.n.Remove(ctx, name)
}

func (r nodeRuntime) Status(ctx context.Context, name string) (string, error) {
	return r.n.Status(ctx, name)
}
