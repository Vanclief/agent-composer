package sandbox

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"

	"github.com/vanclief/ez"
)

// volumeRoot is where msb keeps named volumes on a node, its default.
const volumeRoot = `"$HOME/.microsandbox/volumes"`

// transcriptPaths are what PullVolume copies from a volume: the harness
// session files and the loop's session and cursor files, relative to the
// volume's root.
var transcriptPaths = []string{".claude/projects", ".codex/sessions", "agc-sessions.json", "agc-cursor.json"}

// VolumeExists reports whether the named volume is on the node.
func (n *Node) VolumeExists(ctx context.Context, volume string) (bool, error) {
	_, stderr, exit, err := n.run(ctx, "test -d "+volumeRoot+"/"+quote(volume), nil)
	if err != nil {
		return false, ez.Wrap(err)
	}

	if exit == 0 {
		return true, nil
	}

	if exit == 1 {
		return false, nil
	}

	return false, ez.New(ez.EINTERNAL, "cannot read volume "+volume+" on node "+n.Name+": "+tail(string(stderr)), nil)
}

// PullVolume copies the volume's transcript files (transcriptPaths) from
// the node into dir on this host, which it creates, so they can be read
// here as a local volume is. Files are copied whole on every call: a
// grug: tar over the link is enough for volumes of a few hundred turns;
// if volumes grow to many MB, switch to rsync.
func (n *Node) PullVolume(ctx context.Context, volume string, dir string) error {
	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return ez.New(ez.EINTERNAL, "cannot create "+dir, err)
	}

	// The node lists which of the paths exist, then tars those; tar with
	// nothing to pack is an error, so none is an empty archive.
	script := "cd " + volumeRoot + "/" + quote(volume) + " || exit 2\n" +
		"set --\n" +
		"for p in " + quoteAll(transcriptPaths) + "\ndo\n  [ -e \"$p\" ] && set -- \"$@\" \"$p\"\ndone\n" +
		"[ $# -eq 0 ] && exit 0\n" +
		"exec tar -cf - \"$@\""

	ssh := n.ssh(ctx, []string{"-T"}, "sh -c "+quote(script))

	var stderr bytes.Buffer
	ssh.Stderr = &stderr

	archive, err := ssh.StdoutPipe()
	if err != nil {
		return ez.New(ez.EINTERNAL, "cannot pull volume "+volume+" from node "+n.Name, err)
	}

	untar := exec.CommandContext(ctx, "tar", "-xf", "-", "-C", dir)
	untar.Stdin = archive

	var untarErr bytes.Buffer
	untar.Stderr = &untarErr

	err = ssh.Start()
	if err != nil {
		return ez.New(ez.EINTERNAL, "cannot run ssh for node "+n.Name, err)
	}

	err = untar.Run()
	sshErr := ssh.Wait()

	if sshErr != nil {
		return ez.New(ez.EUNAVAILABLE, "cannot pull volume "+volume+" from node "+n.Name+": "+tail(stderr.String()), sshErr)
	}

	if err != nil {
		return ez.New(ez.EINTERNAL, "cannot unpack volume "+volume+" from node "+n.Name+": "+strings.TrimSpace(untarErr.String()), err)
	}

	return nil
}
