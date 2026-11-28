package sandboxes

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vanclief/ez"

	taskmodels "github.com/vanclief/agent-composer/models/task"
	"github.com/vanclief/agent-composer/task"
)

// Nodes without a host run on this host's runtime, so placement is
// tested with two local nodes of different sizes (ADR 0019).

func TestPlaceFillsNodesInOrderUpToMax(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.api.SetNodes([]Node{{Name: "small", Max: 1}, {Name: "big", Max: 2}}, t.TempDir())

	want := []string{"small", "big", "big"}
	for i, node := range want {
		name := "t" + string(rune('1'+i))
		insertTask(t, env.db, name)

		view, err := env.api.Allocate(ctx, nil, &AllocateRequest{TaskName: name, Sandbox: testSandbox()})
		if err != nil {
			t.Fatal(err)
		}
		if view.Node != node {
			t.Fatalf("sandbox %d placed on %q, want %q", i+1, view.Node, node)
		}
	}
	env.api.Wait()

	insertTask(t, env.db, "t4")

	_, err := env.api.Allocate(ctx, nil, &AllocateRequest{TaskName: "t4", Sandbox: testSandbox()})
	if ez.ErrorCode(err) != ez.EUNAVAILABLE || !strings.Contains(ez.ErrorMessage(err), "small 1/1, big 2/2") {
		t.Fatalf("fourth allocation: %v", err)
	}

	// A stopped sandbox frees its place.
	_, err = env.api.Stop(ctx, nil, &StopRequest{Name: "t1"})
	if err != nil {
		t.Fatal(err)
	}

	view, err := env.api.Allocate(ctx, nil, &AllocateRequest{TaskName: "t4", Sandbox: testSandbox()})
	if err != nil {
		t.Fatal(err)
	}
	if view.Node != "small" {
		t.Fatalf("after a stop placed on %q, want small", view.Node)
	}
	env.api.Wait()
}

func TestPlaceWithoutNodesIsThisHost(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	insertTask(t, env.db, "plain")

	view, err := env.api.Allocate(ctx, nil, &AllocateRequest{TaskName: "plain", Sandbox: testSandbox()})
	if err != nil {
		t.Fatal(err)
	}
	if view.Node != "" {
		t.Fatalf("placed on %q, want this host", view.Node)
	}
	env.api.Wait()
}

func TestANodeNoLongerConfiguredCannotBeDriven(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	owner := insertTask(t, env.db, "moved")

	record := &taskmodels.Sandbox{TaskID: owner.ID, Name: "moved", Node: "gone", Spec: []byte("{}")}
	err := record.Insert(ctx, env.db)
	if err != nil {
		t.Fatal(err)
	}
	booted := record.CreatedAt
	record.BootedAt = &booted
	err = record.Update(ctx, env.db, "booted_at")
	if err != nil {
		t.Fatal(err)
	}

	view, err := env.api.Get(ctx, nil, &GetRequest{Name: "moved"})
	if err != nil {
		t.Fatal(err)
	}
	if view.Status != StatusUnknown || !strings.Contains(view.StatusError, "node gone") {
		t.Fatalf("view of a sandbox on an unconfigured node: %+v", view)
	}

	_, err = env.api.Stop(ctx, nil, &StopRequest{Name: "moved"})
	if ez.ErrorCode(err) != ez.EUNAVAILABLE {
		t.Fatalf("stop: %v", err)
	}
}

func TestHomeGoesWhereTheAgentsVolumeIs(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.api.SetNodes([]Node{{Name: "small", Max: 1}, {Name: "big", Max: 0}}, t.TempDir())

	// small is full once a task's sandbox is on it.
	insertTask(t, env.db, "filler")

	_, err := env.api.Allocate(ctx, nil, &AllocateRequest{TaskName: "filler", Sandbox: testSandbox()})
	if err != nil {
		t.Fatal(err)
	}
	env.api.Wait()

	// The volume of reviewer-1 is on this host, which small is (the first
	// node without a host), so its home goes there, full or not.
	err = os.MkdirAll(filepath.Join(os.Getenv(EnvVolumeRoot), task.VolumeName("reviewer-1")), 0o755)
	if err != nil {
		t.Fatal(err)
	}

	view, err := env.api.AllocateHome(ctx, HomeRequest{Agent: "reviewer-1", Harness: "claude_code", Sandbox: testSandbox()})
	if err != nil {
		t.Fatal(err)
	}
	if view.Node != "small" {
		t.Fatalf("home with a volume here placed on %q, want small", view.Node)
	}

	// An agent with no volume yet is placed like a task: on the node with room.
	view, err = env.api.AllocateHome(ctx, HomeRequest{Agent: "designer-1", Harness: "claude_code", Sandbox: testSandbox()})
	if err != nil {
		t.Fatal(err)
	}
	if view.Node != "big" {
		t.Fatalf("home without a volume placed on %q, want big", view.Node)
	}
	env.api.Wait()
}
