# ADR 0019: A compute node is an SSH host

**Status:** Proposed — 2026-11-07. Builds on [ADR 0003](0003-tasks-run-in-microsandbox-vms.md), [ADR 0005](0005-messaging-transport-and-identity.md), [ADR 0008](0008-tasks-allocate-compute.md) and [ADR 0016](0016-persistent-agents.md).

## Context

agc runs sandboxes on the host `agc rest` runs on: the sandboxes API
drives microsandbox through its in-process Go SDK, each VM dials its
messaging socket over vsock on that host, and transcripts are read from
the host's volume directory. Franco's Mac has no KVM; the rig does. Franco,
2026-11-07: agc should be "a daemon that has modules", compute being "the
VM part that can be turned on/off and with certain capacity", and the
computers should pool, "like Orca where you can use the compute of other
agc computers". Asked how hard that is, the hard rows were all one thing:
putting a second agc daemon on the node means a node API, a proxy for
every socket route, and a second database. The simplification chosen: the
primary stays the only daemon and reaches a node over ssh.

## Decision

1. **A node is an ssh host that runs msb.** The config file's
   `sandboxes.nodes` lists them in order of preference:
   `{ name, host, max }`. `name` (`[a-z0-9-]{1,32}`, unique) goes on the
   sandbox row; `host` is what ssh takes (`host`, `user@host`, an alias
   from `~/.ssh/config`), empty for the host agc runs on; `max` is how
   many live sandboxes the node holds, `0` no limit. With no `nodes`, this
   host runs every sandbox, as before. With `nodes`, only the listed ones
   do, so a Mac with no KVM lists only the rig. Every ssh session runs
   `BatchMode=yes`: keys are set up by hand, agc never answers a prompt.
2. **Every operation on a node is `msb` over ssh.** `executor/sandbox.Node`
   runs the same `msb create` argv the local runtime does (ADR 0004), and
   `msb start|stop|rm`, `msb ps --all --format json` for status,
   `msb exec` for programs (stdin piped, exit status the command's),
   `msb exec --detach --tty` and `msb jobs|attach` for terminals. msb is
   looked for under `~/.local/bin` and `~/.microsandbox/bin` on the node.
3. **Secret values travel on the session's stdin.** `msb create` and
   `msb start` run behind `sh -c 'while read line; do export "$line"; done;
   exec msb "$@"'`, fed `NAME=value` lines: the value is in no command
   line, process list or log on either host, and msb stores a reference
   as it does locally. The secrets file stays on the primary.
4. **The sandbox's socket is forwarded to the node.** The messaging
   listener keeps running in the primary on `<home>/tasks/<name>.sock`;
   for a sandbox on a node an ssh session with `-R <node path>:<local
   path>` puts the socket at `~/.agent_composer/tasks/<name>.sock` on the
   node, and the VM's `--vsock` route dials that. Nothing on the node
   speaks for the sandbox: every socket route (messaging, deliver, shots,
   the agent routes) runs where it did. The session is kept up while the
   listener is: a drop is reopened after 3s, after removing the stale
   socket file (sshd refuses to bind over one). The forward is up before
   the VM is created, checked with `test -S` on the node.
5. **Placement is first fit, homes follow their volume.** An allocation
   takes the first node with room, counting its live sandboxes (allocated,
   not stopped, no boot error); all full is `EUNAVAILABLE` naming each
   node's count. A persistent agent's home (ADR 0016 item 5) goes to the
   node holding `agc-<agent>`, full or not, so a later home reads the
   sessions of the earlier ones; a first home is placed like a task's.
   A sandbox name is taken while its volume is on any node.
6. **Remote volumes are read from a copy.** Transcripts and turns (ADR
   0008 "Disk and transcripts", ADR 0016) read a directory on the primary.
   For a volume on a node, `Node.PullVolume` copies its transcript files
   (`.claude/projects`, `.codex/sessions`, `agc-sessions.json`,
   `agc-cursor.json`) with `tar` over ssh into
   `<home>/volumes/<node>/<volume>` on every request, and the readers open
   that. The volume on the node stays the source of truth; the copy is
   never written and never served as a volume.
7. **The row says where.** `sandboxes.node` names the node, empty for this
   host (every sandbox booted before this ADR). `SandboxView.node` carries
   it, `agc sandbox list` shows it as NODE (`local` for this host), and
   `agc config` lists the nodes. A row naming a node no longer in the
   config file reads as `unknown` with the reason and cannot be driven.

## Rationale

- The `Runtime` seam already existed: the sandboxes API never touched msb
  directly, so a node is a second implementation of it, and the local one
  is untouched.
- The `--server` client proved the REST shapes work across hosts, but
  the socket is what every agent in a VM uses every minute, and
  forwarding it costs one ssh option where a node daemon would cost a
  proxy of every route and a way to trust it.
- One daemon, one database, one secrets file: what ADR 0004 and ADR 0018
  keep on the primary stays there.

## Alternatives considered

- **A node daemon (`agc node`) with its own API.** The orca-style mesh.
  Rejected for now: a proxy for every socket route, a node registry with
  authentication, and a second place secrets live. The primary now routes
  by node, so swapping ssh for a node daemon later touches
  `executor/sandbox.Node` and nothing above it.
- **The microsandbox cloud backend.** The SDK's only remote backend is
  microsandbox's hosted service, not a self-hosted node.
- **Reading remote volumes over SFTP or sshfs.** The turns reader parses
  every session file on every request through `os.Root`; a copy keeps
  that code and its path checks unchanged, at the cost of the copy. If
  volumes grow past a few MB, switch the copy to rsync.

## Consequences

- A sandbox on a node needs the primary up: its socket is a forward from
  the primary's process. A primary restart resumes every running
  sandbox's listener and forward (`Resume`).
- Terminal attach over a node has no resize and no replay: `msb attach`
  runs in a session with a remote tty, and the size is the one the
  session opened with.
- `msb ps --format json` and `msb jobs --format json` are read by field
  name (`name`, `status`/`state`, `id`, `command`); a shape msb changes
  is a clear error, not a wrong status.
- Specs are validated against the node's cores by msb, not this host's.
