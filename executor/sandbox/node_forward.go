package sandbox

import (
	"context"
	"path"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/vanclief/ez"
)

// SocketDir is where a node keeps the forwarded sandbox sockets: the same
// place agc keeps them on this host, under the node's home.
func (n *Node) SocketDir(ctx context.Context) (string, error) {
	home, err := n.Home(ctx)
	if err != nil {
		return "", ez.Wrap(err)
	}

	return path.Join(home, ".agent_composer", "tasks"), nil
}

// Forward is a unix socket on the node that reaches a socket on this host:
// the sandbox's messaging socket, which the VM dials over vsock as if agc
// ran on the node. It is an ssh session with a reverse forward, kept up
// until Stop: a session that drops is opened again after a pause.
type Forward struct {
	cancel context.CancelFunc
	done   chan struct{}
}

const (
	// forwardReady bounds waiting for the node's socket to appear.
	forwardReady = 20 * time.Second
	// forwardRetry is the pause before a dropped session is reopened.
	forwardRetry = 3 * time.Second
)

// Forward opens remote on the node, reaching local on this host, and
// returns once the node's socket exists. The forward's session is bound
// to ctx and to Stop.
func (n *Node) Forward(ctx context.Context, local string, remote string) (*Forward, error) {
	ctx, cancel := context.WithCancel(ctx)
	f := &Forward{cancel: cancel, done: make(chan struct{})}

	err := n.prepareSocket(ctx, remote)
	if err != nil {
		cancel()
		return nil, ez.Wrap(err)
	}

	started := make(chan error, 1)

	go f.keep(ctx, n, local, remote, started)

	err = <-started
	if err != nil {
		cancel()
		<-f.done
		return nil, ez.Wrap(err)
	}

	return f, nil
}

// Stop closes the session and removes the node's socket.
func (f *Forward) Stop(ctx context.Context, n *Node, remote string) {
	f.cancel()
	<-f.done

	_, _, _, err := n.run(ctx, "rm -f "+quote(remote), nil)
	if err != nil {
		log.Warn().Err(err).Str("node", n.Name).Str("socket", remote).Msg("cannot remove the node's socket")
	}
}

// prepareSocket makes the socket's directory on the node and removes a
// stale socket: sshd refuses to bind over an existing file.
func (n *Node) prepareSocket(ctx context.Context, remote string) error {
	_, stderr, exit, err := n.run(ctx, "mkdir -p "+quote(path.Dir(remote))+" && rm -f "+quote(remote), nil)
	if err != nil {
		return ez.Wrap(err)
	}

	if exit != 0 {
		return ez.New(ez.EINTERNAL, "cannot prepare socket "+remote+" on node "+n.Name+": "+tail(string(stderr)), nil)
	}

	return nil
}

// keep runs the forwarding session until ctx ends, reopening it when it
// drops. started gets the first session's outcome: nil once the node's
// socket exists, else why it does not.
func (f *Forward) keep(ctx context.Context, n *Node, local string, remote string, started chan<- error) {
	defer close(f.done)

	first := true
	for {
		cmd := n.ssh(ctx, []string{"-N", "-T", "-o", "ExitOnForwardFailure=yes", "-R", remote + ":" + local}, "")

		err := cmd.Start()
		if err != nil {
			if first {
				started <- ez.New(ez.EINTERNAL, "cannot run ssh for node "+n.Name, err)
				return
			}
		}

		if err == nil && first {
			err = n.waitSocket(ctx, remote)
			if err != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				started <- ez.Wrap(err)
				return
			}

			started <- nil
		}
		first = false

		if err == nil {
			err = cmd.Wait()
		}

		if ctx.Err() != nil {
			return
		}

		log.Warn().Err(err).Str("node", n.Name).Str("socket", remote).Msg("socket forward dropped, reopening")

		select {
		case <-ctx.Done():
			return
		case <-time.After(forwardRetry):
		}

		err = n.prepareSocket(ctx, remote)
		if err != nil {
			log.Warn().Err(err).Str("node", n.Name).Str("socket", remote).Msg("cannot prepare the node's socket")
		}
	}
}

// waitSocket polls until the socket exists on the node.
func (n *Node) waitSocket(ctx context.Context, remote string) error {
	deadline := time.Now().Add(forwardReady)
	for {
		_, _, exit, err := n.run(ctx, "test -S "+quote(remote), nil)
		if err != nil {
			return ez.Wrap(err)
		}

		if exit == 0 {
			return nil
		}

		if time.Now().After(deadline) {
			return ez.New(ez.EUNAVAILABLE, "socket "+remote+" did not appear on node "+n.Name+" within "+forwardReady.String(), nil)
		}

		select {
		case <-ctx.Done():
			return ez.New(ez.EUNAVAILABLE, "socket forward to node "+n.Name+" cancelled", ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}
