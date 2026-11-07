package controller

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/vanclief/ez"
)

// BuiltinKeepDone is how long a done task's stopped sandbox is kept when
// neither the config file nor the environment sets keep_done (ADR 0008
// "Garbage collection").
const BuiltinKeepDone = 24 * time.Hour

// SandboxesSettings is the sandboxes: block of the config file.
type SandboxesSettings struct {
	// KeepDone is how long after its task is done a stopped sandbox is
	// kept before agc rest deletes it, a Go duration such as 24h; 0
	// disables the collector.
	KeepDone string `mapstructure:"keep_done" json:"keep_done"`
	// Nodes are the compute nodes sandboxes are placed on, in order of
	// preference (ADR 0019). Unset, this host runs every sandbox; set,
	// only the listed nodes do, and this host only when one of them has
	// no host.
	Nodes []NodeSettings `mapstructure:"nodes" json:"nodes"`
}

// NodeSettings is one entry of sandboxes.nodes: a compute node.
type NodeSettings struct {
	// Name identifies the node on sandbox rows; [a-z0-9-], unique.
	Name string `mapstructure:"name" json:"name"`
	// Host is the ssh destination (host, user@host or a ~/.ssh/config
	// alias). Empty means this host.
	Host string `mapstructure:"host" json:"host"`
	// Max is how many sandboxes the node runs at once; 0 is no limit.
	Max int `mapstructure:"max" json:"max"`
}

var nodeNameRe = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// Nodes returns the configured compute nodes, checked: names are
// required, well formed and unique, max is not negative.
func (controller *Controller) Nodes() ([]NodeSettings, error) {
	return ResolveNodes(controller.Config.Sandboxes)
}

// ResolveNodes checks configured's nodes.
func ResolveNodes(configured SandboxesSettings) ([]NodeSettings, error) {
	seen := map[string]bool{}
	for i, node := range configured.Nodes {
		if !nodeNameRe.MatchString(node.Name) {
			return nil, ez.New(ez.EINVALID, fmt.Sprintf("sandboxes.nodes[%d]: name must be 1 to 32 of a-z, 0-9 or -", i), nil)
		}

		if seen[node.Name] {
			return nil, ez.New(ez.EINVALID, "sandboxes.nodes: node "+node.Name+" is listed twice", nil)
		}
		seen[node.Name] = true

		if node.Max < 0 {
			return nil, ez.New(ez.EINVALID, "sandboxes.nodes: node "+node.Name+" has a negative max", nil)
		}
	}

	return configured.Nodes, nil
}

// KeepDone returns the sandboxes' grace period: AGC_SANDBOX_KEEP_DONE
// overrides the config file, which overrides the built-in 24h. 0 means
// the collector is off.
func (controller *Controller) KeepDone() (time.Duration, error) {
	return ResolveKeepDone(controller.Config.Sandboxes)
}

// ResolveKeepDone applies the environment and the built-in fallback to
// configured.
func ResolveKeepDone(configured SandboxesSettings) (time.Duration, error) {
	value := firstSet(os.Getenv("AGC_SANDBOX_KEEP_DONE"), configured.KeepDone)
	if value == "" {
		return BuiltinKeepDone, nil
	}

	return ParseKeep(value)
}

// ParseKeep parses a grace period: a Go duration such as 24h or 90m, or a
// bare 0. A negative one is refused.
func ParseKeep(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "0" {
		return 0, nil
	}

	keep, err := time.ParseDuration(value)
	if err != nil {
		return 0, ez.New(ez.EINVALID, "keep "+value+" is not a duration such as 24h", err)
	}

	if keep < 0 {
		return 0, ez.New(ez.EINVALID, "keep "+value+" is negative", nil)
	}

	return keep, nil
}
