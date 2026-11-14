package agents

import (
	"context"
	"database/sql"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	"github.com/vanclief/ez"
	_ "modernc.org/sqlite"

	"github.com/vanclief/agent-composer/core/controller"
	"github.com/vanclief/agent-composer/core/events"
	"github.com/vanclief/agent-composer/core/resources/knowledge"
	"github.com/vanclief/agent-composer/core/resources/sandboxes"
	"github.com/vanclief/agent-composer/core/resources/tasks"
	"github.com/vanclief/agent-composer/executor"
	"github.com/vanclief/agent-composer/executor/sandbox"
	"github.com/vanclief/agent-composer/messaging"
	msgclient "github.com/vanclief/agent-composer/messaging/client"
	accountmodels "github.com/vanclief/agent-composer/models/account"
	"github.com/vanclief/agent-composer/models/agent"
	msgmodels "github.com/vanclief/agent-composer/models/messaging"
	taskmodels "github.com/vanclief/agent-composer/models/task"
	"github.com/vanclief/agent-composer/task"
)

// fakeRuntime boots, starts and stops every sandbox at once and records
// the calls. A non-nil gate holds every Create until it is closed.
type fakeRuntime struct {
	mu       sync.Mutex
	statuses map[string]string
	specs    map[string]sandbox.Spec
	calls    []string
	gate     chan struct{}
}

func (f *fakeRuntime) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeRuntime) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeRuntime) set(name string, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses[name] = status
}

func (f *fakeRuntime) Create(ctx context.Context, spec sandbox.Spec) (sandboxes.Sandbox, error) {
	f.record("create " + spec.Name)
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	f.statuses[spec.Name] = "running"
	f.specs[spec.Name] = spec
	f.mu.Unlock()
	return &fakeSandbox{rt: f}, nil
}

func (f *fakeRuntime) Connect(ctx context.Context, name string) (sandboxes.Sandbox, error) {
	return &fakeSandbox{rt: f}, nil
}

func (f *fakeRuntime) Start(ctx context.Context, name string, secrets []sandbox.Secret) error {
	f.record("start " + name)
	f.set(name, "running")
	return nil
}

func (f *fakeRuntime) Stop(ctx context.Context, name string) error {
	f.record("stop " + name)
	f.set(name, "stopped")
	return nil
}

func (f *fakeRuntime) Remove(ctx context.Context, name string) error {
	f.record("remove " + name)
	f.mu.Lock()
	delete(f.statuses, name)
	f.mu.Unlock()
	return nil
}

func (f *fakeRuntime) Status(ctx context.Context, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	status, ok := f.statuses[name]
	if !ok {
		return "", ez.New(ez.ENOTFOUND, "cannot find sandbox "+name, nil)
	}
	return status, nil
}

// fakeSandbox succeeds at every boot step and records the files written
// and the terminal started. Other methods panic on the nil embedded
// interface, which no test reaches.
type fakeSandbox struct {
	executor.TerminalExecutor
	rt *fakeRuntime
}

func (s *fakeSandbox) Run(ctx context.Context, cmd executor.Command) (*executor.Result, error) {
	return &executor.Result{}, nil
}

func (s *fakeSandbox) WriteFile(ctx context.Context, path string, data []byte) error {
	s.rt.record("write " + path)
	return nil
}

func (s *fakeSandbox) StartTerminal(ctx context.Context, cmd executor.Command) (*executor.Terminal, error) {
	s.rt.record("terminal " + strings.Join(append([]string{cmd.Name}, cmd.Args...), " "))
	return &executor.Terminal{ID: "job_1", Running: true}, nil
}

// ListTerminals lists nothing: a home only starts from stopped.
func (s *fakeSandbox) ListTerminals(ctx context.Context) ([]executor.Terminal, error) {
	return nil, nil
}

func (s *fakeSandbox) Detach(ctx context.Context) error {
	return nil
}

type testEnv struct {
	api   *API
	tasks *tasks.API
	sbx   *sandboxes.API
	rt    *fakeRuntime
	db    *bun.DB
	msg   *messaging.Service
	bus   *events.Bus
}

const testSandbox = `sandbox:
  image: agc-agent
  disk: 4G
`

// templates are the roles the tests use: reviewer reads nothing extra,
// watcher reads #ci-*, main reads every channel, designer runs at high
// effort.
var templates = map[string]string{
	"designer.yaml": "harness: claude_code\nmodel: claude-opus-5-5\neffort: high\nreads: []\n" + testSandbox + "instructions: Design.\n",
	"reviewer.yaml": "harness: claude_code\nidle: 20m\nreads: []\n" + testSandbox + "instructions: |\n  Review.\n",
	"watcher.yaml":  "harness: codex_cli\nmodel: gpt-5\nreads: ['#ci-*']\n" + testSandbox + "instructions: Watch CI.\n",
	"main.yaml":     "harness: claude_code\nreads: ['*']\n" + testSandbox + "instructions: Route.\n",
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	sqldb, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	// Every pooled connection would get its own :memory: database.
	sqldb.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = sqldb.Close()
	})

	db := bun.NewDB(sqldb, sqlitedialect.New())
	tables := []interface{}{
		(*taskmodels.Task)(nil),
		(*taskmodels.Sandbox)(nil),
		(*accountmodels.Account)(nil),
		(*msgmodels.Participant)(nil),
		(*msgmodels.Message)(nil),
		(*msgmodels.ChannelArchive)(nil),
		(*agent.Agent)(nil),
	}
	for _, table := range tables {
		_, err = db.NewCreateTable().Model(table).Exec(context.Background())
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	for name, body := range templates {
		err = os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	// Unix socket paths are capped near 104 bytes, too short for
	// t.TempDir() on macOS.
	socketDir, err := os.MkdirTemp("", "agc")
	if err != nil {
		t.Fatal(err)
	}

	rt := &fakeRuntime{statuses: map[string]string{}, specs: map[string]sandbox.Spec{}}
	bus := events.New()
	msg := messaging.NewService(db)
	t.Setenv(sandboxes.EnvVolumeRoot, t.TempDir())
	sandboxesAPI := sandboxes.New(context.Background(), db, msg, rt, "", socketDir)
	defaults := controller.DefaultsSettings{Harness: "claude_code", Model: "claude-opus-5-5", Owner: "franco"}
	tasksAPI := tasks.New(db, sandboxesAPI, msg, defaults, "", task.Store{Dir: filepath.Join(t.TempDir(), "specs")})
	tasksAPI.SetEvents(bus)
	api := New(db, tasksAPI, msg, defaults, dir)
	api.SetEvents(bus)

	t.Cleanup(func() {
		api.Wait()
		sandboxesAPI.Wait()
		_ = os.RemoveAll(socketDir)
	})

	return &testEnv{api: api, tasks: tasksAPI, sbx: sandboxesAPI, rt: rt, db: db, msg: msg, bus: bus}
}

func (env *testEnv) create(t *testing.T, role string) *AgentView {
	t.Helper()

	view, err := env.api.Create(context.Background(), nil, &CreateRequest{Role: role})
	if err != nil {
		t.Fatal(err)
	}

	return view
}

func (env *testEnv) get(t *testing.T, name string) *AgentView {
	t.Helper()

	view, err := env.api.Get(context.Background(), nil, &GetRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}

	return view
}

// wake wakes name and waits for its home to boot.
func (env *testEnv) wake(t *testing.T, name string) *AgentView {
	t.Helper()

	_, err := env.api.Wake(context.Background(), nil, &WakeRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	env.sbx.Wait()

	return env.get(t, name)
}

func TestEffortFromTemplateToHomeCommand(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	designer := env.create(t, "designer")
	if designer.Effort != "high" {
		t.Fatalf("view effort = %q, want high", designer.Effort)
	}

	record, err := agent.GetAgentByName(ctx, env.db, designer.Name)
	if err != nil {
		t.Fatal(err)
	}
	if record.Effort != "high" {
		t.Fatalf("row effort = %q, want high", record.Effort)
	}

	want := "/usr/local/bin/agc agent run --agent designer-1 --harness claude_code --model claude-opus-5-5 --effort high --brief /home/agent/AGENT.md"
	if Command(record) != want {
		t.Fatalf("command = %q, want %q", Command(record), want)
	}

	env.wake(t, designer.Name)
	calls := env.rt.Calls()
	if len(calls) == 0 || calls[len(calls)-1] != "terminal "+want {
		t.Fatalf("calls = %q, want the home job %q", calls, want)
	}

	// The request overrides the template; the default leaves no flag.
	low, err := env.api.Create(ctx, nil, &CreateRequest{Role: "designer", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	if low.Effort != "low" {
		t.Fatalf("override effort = %q, want low", low.Effort)
	}

	reviewer := env.create(t, "reviewer")
	record, err = agent.GetAgentByName(ctx, env.db, reviewer.Name)
	if err != nil {
		t.Fatal(err)
	}
	if reviewer.Effort != "" || strings.Contains(Command(record), "--effort") {
		t.Fatalf("reviewer effort = %q, command %q: want none", reviewer.Effort, Command(record))
	}

	_, err = env.api.Create(ctx, nil, &CreateRequest{Role: "designer", Effort: "huge"})
	if ez.ErrorCode(err) != ez.EINVALID || !strings.Contains(ez.ErrorMessage(err), "low, medium, high, xhigh") {
		t.Fatalf("invalid request effort: %v, want EINVALID naming the allowed values", err)
	}

	err = Template{Effort: "huge"}.Validate()
	if ez.ErrorCode(err) != ez.EINVALID || !strings.Contains(ez.ErrorMessage(err), "low, medium, high, xhigh") {
		t.Fatalf("invalid template effort: %v, want EINVALID naming the allowed values", err)
	}

	err = os.WriteFile(filepath.Join(env.api.dir, "loud.yaml"), []byte("harness: claude_code\neffort: huge\n"+testSandbox), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.api.Create(ctx, nil, &CreateRequest{Role: "loud"})
	if ez.ErrorCode(err) != ez.EINVALID || !strings.Contains(ez.ErrorMessage(err), "low, medium, high, xhigh") {
		t.Fatalf("template with an invalid effort: %v, want EINVALID naming the allowed values", err)
	}
}

func TestCreateNumbersPerRoleAndNeverReuses(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	first := env.create(t, "reviewer")
	if first.Name != "reviewer-1" || first.Role != "reviewer" || first.Kept || first.State != StateAsleep || first.Home != nil {
		t.Fatalf("first = %+v", first)
	}
	if first.Harness != "claude_code" || first.Model != "claude-opus-5-5" || first.Owner != "franco" {
		t.Fatalf("first harness, model, owner = %s %s %s, want the defaults", first.Harness, first.Model, first.Owner)
	}
	if !reflect.DeepEqual(first.Tasks, []AgentTask{}) {
		t.Fatalf("tasks = %#v, want empty and not nil", first.Tasks)
	}
	if len(first.Conversations) != 1 || first.Conversations[0].Channel != "#reviewer-1" || first.LastActiveAt != nil {
		t.Fatalf("conversations = %+v, last_active_at = %v: want the DM only, never active", first.Conversations, first.LastActiveAt)
	}

	// The role is case-insensitive and keeps the case it was typed in.
	second := env.create(t, "Reviewer")
	if second.Name != "reviewer-2" || second.Role != "Reviewer" {
		t.Fatalf("second = %+v", second)
	}

	// Each role counts on its own; the template's harness and model win
	// over the defaults.
	watcher := env.create(t, "watcher")
	if watcher.Name != "watcher-1" || watcher.Harness != "codex_cli" || watcher.Model != "gpt-5" {
		t.Fatalf("watcher = %+v", watcher)
	}

	// A kept agent keeps its number, so reviewer-2 is never handed out
	// again.
	_, err := env.api.Keep(ctx, nil, &KeepRequest{Agent: "reviewer-2", Name: "ada"})
	if err != nil {
		t.Fatal(err)
	}

	third := env.create(t, "reviewer")
	if third.Name != "reviewer-3" {
		t.Fatalf("third = %s, want reviewer-3", third.Name)
	}

	// A name kept as another agent's is skipped.
	_, err = env.api.Keep(ctx, nil, &KeepRequest{Agent: "reviewer-3", Name: "reviewer-4"})
	if err != nil {
		t.Fatal(err)
	}

	fifth := env.create(t, "reviewer")
	if fifth.Name != "reviewer-5" {
		t.Fatalf("fifth = %s, want reviewer-5", fifth.Name)
	}

	// A kept agent that changes role keeps its number in the role it was
	// born in.
	env.create(t, "main")
	_, err = env.api.Keep(ctx, nil, &KeepRequest{Agent: "main-1", Name: "boss", Role: "reviewer"})
	if err != nil {
		t.Fatal(err)
	}
	name := env.create(t, "main").Name
	if name != "main-2" {
		t.Fatalf("main after a role change = %s, want main-2", name)
	}
	name = env.create(t, "reviewer").Name
	if name != "reviewer-6" {
		t.Fatalf("reviewer after a role change = %s, want reviewer-6", name)
	}

	// The request's harness wins; a harness unlike the template's takes
	// no model from it.
	codex, err := env.api.Create(ctx, nil, &CreateRequest{Role: "reviewer", Harness: "codex_cli"})
	if err != nil {
		t.Fatal(err)
	}
	if codex.Harness != "codex_cli" || codex.Model != "" {
		t.Fatalf("codex = %+v", codex)
	}

	_, err = env.api.Create(ctx, nil, &CreateRequest{Role: "writer"})
	if ez.ErrorCode(err) != ez.EINVALID || !strings.Contains(ez.ErrorMessage(err), "writer.yaml") {
		t.Fatalf("unknown role: %v, want EINVALID naming writer.yaml", err)
	}

	_, err = env.api.Create(ctx, nil, &CreateRequest{Role: "../main"})
	if ez.ErrorCode(err) != ez.EINVALID {
		t.Fatalf("role with a path: %v, want EINVALID", err)
	}

	_, err = env.api.Create(ctx, nil, &CreateRequest{Role: "reviewer", Harness: "vim"})
	if ez.ErrorCode(err) != ez.EINVALID {
		t.Fatalf("unknown harness: %v, want EINVALID", err)
	}
}

func TestKeepRenamesAndRefusesTakenNames(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.create(t, "reviewer")
	env.create(t, "reviewer")

	_, err := env.tasks.Create(ctx, nil, &tasks.CreateRequest{Title: "Review 42", Brief: "Review it.", Manager: "reviewer-1"})
	if err != nil {
		t.Fatal(err)
	}

	woken := env.wake(t, "reviewer-1")
	if woken.Home == nil || *woken.Home != "reviewer-1" {
		t.Fatalf("home = %v, want reviewer-1", woken.Home)
	}

	kept, err := env.api.Keep(ctx, nil, &KeepRequest{Agent: "reviewer-1", Name: "ada", Role: "watcher"})
	if err != nil {
		t.Fatal(err)
	}
	if kept.Name != "ada" || !kept.Kept || kept.Role != "watcher" {
		t.Fatalf("kept = %+v", kept)
	}
	// The home keeps its name; the tasks follow the agent.
	if kept.Home == nil || *kept.Home != "reviewer-1" || kept.State != StateAwake {
		t.Fatalf("kept home = %v, state %s", kept.Home, kept.State)
	}
	if !reflect.DeepEqual(kept.Tasks, []AgentTask{{Name: "review-42", Status: "open"}}) {
		t.Fatalf("kept tasks = %+v", kept.Tasks)
	}
	if kept.Conversations[0].Channel != "#ada" {
		t.Fatalf("conversations = %+v, want the DM under the new name first", kept.Conversations)
	}

	home, err := env.sbx.Home(ctx, "reviewer-1")
	if err != nil {
		t.Fatal(err)
	}
	if home.Agent != "ada" || home.Task != "" {
		t.Fatalf("home agent = %q, task = %q, want ada and none", home.Agent, home.Task)
	}

	_, err = env.api.Get(ctx, nil, &GetRequest{Name: "reviewer-1"})
	if ez.ErrorCode(err) != ez.ENOTFOUND {
		t.Fatalf("old name: %v, want ENOTFOUND", err)
	}

	// Renaming a kept agent again, and to its own name, both work.
	_, err = env.api.Keep(ctx, nil, &KeepRequest{Agent: "ada", Name: "ada"})
	if err != nil {
		t.Fatal(err)
	}

	_, err = env.api.Keep(ctx, nil, &KeepRequest{Agent: "reviewer-2", Name: "ada"})
	if ez.ErrorCode(err) != ez.ECONFLICT {
		t.Fatalf("taken name: %v, want ECONFLICT", err)
	}

	for _, bad := range []string{"Ada", "ada!", "-ada", "ada--b", "", strings.Repeat("a", 33)} {
		_, err = env.api.Keep(ctx, nil, &KeepRequest{Agent: "reviewer-2", Name: bad})
		if ez.ErrorCode(err) != ez.EINVALID {
			t.Fatalf("name %q: %v, want EINVALID", bad, err)
		}
	}

	_, err = env.api.Keep(ctx, nil, &KeepRequest{Agent: "reviewer-2", Name: "bob", Role: "writer"})
	if ez.ErrorCode(err) != ez.EINVALID {
		t.Fatalf("role without a template: %v, want EINVALID", err)
	}

	_, err = env.api.Keep(ctx, nil, &KeepRequest{Agent: "nobody", Name: "bob"})
	if ez.ErrorCode(err) != ez.ENOTFOUND {
		t.Fatalf("unknown agent: %v, want ENOTFOUND", err)
	}
}

func TestStateFollowsTheHomeSandbox(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.create(t, "reviewer")

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	updates := env.bus.Subscribe(subCtx)

	// The first wake allocates the home and answers waking while it boots.
	env.rt.gate = make(chan struct{})
	waking, err := env.api.Wake(ctx, nil, &WakeRequest{Name: "reviewer-1"})
	if err != nil {
		t.Fatal(err)
	}
	if waking.State != StateWaking || waking.Home == nil || *waking.Home != "reviewer-1" || waking.LastActiveAt == nil {
		t.Fatalf("waking = %+v", waking)
	}

	// Waking again while it boots does nothing.
	_, err = env.api.Wake(ctx, nil, &WakeRequest{Name: "reviewer-1"})
	if err != nil {
		t.Fatal(err)
	}
	close(env.rt.gate)
	env.sbx.Wait()
	env.rt.gate = nil

	awake := env.get(t, "reviewer-1")
	if awake.State != StateAwake {
		t.Fatalf("state = %s, want awake", awake.State)
	}

	spec := env.rt.specs["reviewer-1"]
	if spec.Env[sandboxes.EnvAgent] != "reviewer-1" || spec.Env[task.EnvTask] != "" || spec.DiskMiB != 4096 {
		t.Fatalf("home spec env = %v, disk %d MiB", spec.Env, spec.DiskMiB)
	}

	wantCalls := []string{
		"create reviewer-1",
		"write " + sandboxes.AgentBriefPath,
		"terminal /usr/local/bin/agc agent run --agent reviewer-1 --harness claude_code --model claude-opus-5-5 --brief /home/agent/AGENT.md",
	}
	if !reflect.DeepEqual(env.rt.Calls(), wantCalls) {
		t.Fatalf("calls = %q, want %q", env.rt.Calls(), wantCalls)
	}

	// The home is a sandbox with no task, linked to its agent.
	list, err := env.sbx.List(ctx, nil, &sandboxes.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Sandboxes) != 1 || list.Sandboxes[0].Agent != "reviewer-1" || list.Sandboxes[0].Task != "" || list.Sandboxes[0].Instructions != "Review.\n" {
		t.Fatalf("sandboxes = %+v", list.Sandboxes)
	}

	// Waking an awake agent does nothing.
	env.wake(t, "reviewer-1")
	if len(env.rt.Calls()) != len(wantCalls) {
		t.Fatalf("wake on an awake agent called the runtime: %q", env.rt.Calls())
	}

	asleep, err := env.api.Sleep(ctx, nil, &SleepRequest{Name: "reviewer-1"})
	if err != nil {
		t.Fatal(err)
	}
	if asleep.State != StateAsleep || asleep.Home == nil {
		t.Fatalf("asleep = %+v", asleep)
	}

	_, err = env.api.Sleep(ctx, nil, &SleepRequest{Name: "reviewer-1"})
	if ez.ErrorCode(err) != ez.ECONFLICT {
		t.Fatalf("sleep while asleep: %v, want ECONFLICT", err)
	}

	// A stopped home is started, not allocated again, and its agent loop
	// runs again.
	again := env.wake(t, "reviewer-1")
	if again.State != StateAwake {
		t.Fatalf("state = %s, want awake", again.State)
	}
	calls := env.rt.Calls()
	wantLast := []string{"start reviewer-1", wantCalls[2]}
	if len(calls) < 2 || !reflect.DeepEqual(calls[len(calls)-2:], wantLast) {
		t.Fatalf("calls = %q, want %q last", calls, wantLast)
	}

	// Any other status of the home is the agent's state, verbatim.
	env.rt.set("reviewer-1", "stopping")
	state := env.get(t, "reviewer-1").State
	if state != "stopping" {
		t.Fatalf("state = %s, want stopping", state)
	}

	_, err = env.api.Wake(ctx, nil, &WakeRequest{Name: "reviewer-1"})
	if ez.ErrorCode(err) != ez.ECONFLICT {
		t.Fatalf("wake while stopping: %v, want ECONFLICT", err)
	}

	// Every state change was published as agent.state.
	states := []string{}
	for len(updates) > 0 {
		event := <-updates
		if event.Type != events.AgentState {
			continue
		}
		states = append(states, event.Data.(StateEvent).Agent.State)
	}
	want := []string{StateWaking, StateAwake, StateAsleep, StateAwake}
	if !reflect.DeepEqual(states, want) {
		t.Fatalf("agent.state = %q, want %q", states, want)
	}
}

func TestFailedHomeIsShownAndAllocatedAgain(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.create(t, "reviewer")
	env.wake(t, "reviewer-1")

	record, err := taskmodels.GetSandboxByName(ctx, env.db, "reviewer-1")
	if err != nil {
		t.Fatal(err)
	}
	msg := "boom"
	record.BootError = &msg
	err = record.Update(ctx, env.db, "boot_error")
	if err != nil {
		t.Fatal(err)
	}

	state := env.get(t, "reviewer-1").State
	if state != sandboxes.StatusFailed {
		t.Fatalf("state = %s, want failed", state)
	}

	// The volume of the failed home stays, so the new home takes the next
	// free name.
	err = os.MkdirAll(filepath.Join(os.Getenv(sandboxes.EnvVolumeRoot), task.VolumeName("reviewer-1")), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	view := env.wake(t, "reviewer-1")
	if view.State != StateAwake || view.Home == nil || *view.Home != "reviewer-1-2" {
		t.Fatalf("view = %+v", view)
	}
}

func TestDeleteRemovesTheHomeAndKeepsTheVolume(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.create(t, "reviewer")
	env.create(t, "reviewer")
	env.wake(t, "reviewer-1")

	deleted, err := env.api.Delete(ctx, nil, &DeleteRequest{Name: "reviewer-1"})
	if err != nil {
		t.Fatal(err)
	}
	if !deleted.Deleted || deleted.Name != "reviewer-1" {
		t.Fatalf("deleted = %+v", deleted)
	}

	_, err = taskmodels.GetSandboxByName(ctx, env.db, "reviewer-1")
	if ez.ErrorCode(err) != ez.ENOTFOUND {
		t.Fatalf("home after delete: %v, want ENOTFOUND", err)
	}

	calls := env.rt.Calls()
	if calls[len(calls)-1] != "remove reviewer-1" {
		t.Fatalf("calls = %q, want the home removed", calls)
	}

	// An agent that never woke has no home to delete.
	_, err = env.api.Delete(ctx, nil, &DeleteRequest{Name: "reviewer-2"})
	if err != nil {
		t.Fatal(err)
	}

	list, err := env.api.List(ctx, nil, &ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Agents) != 0 {
		t.Fatalf("agents = %+v, want none", list.Agents)
	}

	_, err = env.api.Delete(ctx, nil, &DeleteRequest{Name: "reviewer-1"})
	if ez.ErrorCode(err) != ez.ENOTFOUND {
		t.Fatalf("delete twice: %v, want ENOTFOUND", err)
	}
}

// postAs joins name with caller and posts body in channel.
func (env *testEnv) postAs(t *testing.T, caller messaging.Caller, name string, channel string, body string) {
	t.Helper()

	env.postKindAs(t, caller, name, channel, body, "")
}

// postKindAs is postAs with a kind: question asks.
func (env *testEnv) postKindAs(t *testing.T, caller messaging.Caller, name string, channel string, body string, kind string) {
	t.Helper()
	ctx := context.Background()

	p, err := env.msg.Join(ctx, caller, name)
	if err != nil {
		t.Fatal(err)
	}

	_, err = env.msg.Post(ctx, caller, p.ID, channel, body, nil, kind)
	if err != nil {
		t.Fatal(err)
	}

	env.api.Wait()
	env.sbx.Wait()
}

func TestChannelsOfAnAgent(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.create(t, "watcher")

	for _, title := range []string{"Fix CI", "Bump deps"} {
		_, err := env.tasks.Create(ctx, nil, &tasks.CreateRequest{Title: title, Brief: "Do it.", Manager: "watcher-1"})
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := env.tasks.Create(ctx, nil, &tasks.CreateRequest{Title: "Not mine", Brief: "Do it.", Manager: "franco"})
	if err != nil {
		t.Fatal(err)
	}

	for _, channel := range []string{"#ci-main", "#ci-nightly", "#general"} {
		_, err = env.msg.PostAsSystem(ctx, channel, "hello")
		if err != nil {
			t.Fatal(err)
		}
	}

	record, err := agent.GetAgentByName(ctx, env.db, "watcher-1")
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := env.api.template(record.Role)
	if err != nil {
		t.Fatal(err)
	}

	reads, err := env.api.Reads(ctx, record, tmpl)
	if err != nil {
		t.Fatal(err)
	}
	wantReads := []string{"#watcher-1", "#fix-ci", "#bump-deps", "#ci-*"}
	if !reflect.DeepEqual(reads, wantReads) {
		t.Fatalf("reads = %q, want %q", reads, wantReads)
	}

	channels, err := env.api.Channels(ctx, record, tmpl)
	if err != nil {
		t.Fatal(err)
	}
	wantChannels := []string{"#watcher-1", "#fix-ci", "#bump-deps", "#ci-main", "#ci-nightly"}
	if !reflect.DeepEqual(channels, wantChannels) {
		t.Fatalf("channels = %q, want %q", channels, wantChannels)
	}

	view := env.get(t, "watcher-1")
	wantTasks := []AgentTask{{Name: "fix-ci", Status: "open"}, {Name: "bump-deps", Status: "open"}}
	if !reflect.DeepEqual(view.Tasks, wantTasks) {
		t.Fatalf("tasks = %+v, want %+v", view.Tasks, wantTasks)
	}

	// Conversations: the inbox, then the tasks' channels (each with the
	// opening agc posted), then where the agent posted itself.
	got := []string{}
	for _, c := range view.Conversations {
		got = append(got, c.Channel)
	}
	if !reflect.DeepEqual(got, []string{"#watcher-1", "#fix-ci", "#bump-deps"}) {
		t.Fatalf("conversations = %q", got)
	}
	if view.LastActiveAt == nil || !view.LastActiveAt.Equal(view.Conversations[2].LastAt) {
		t.Fatalf("last_active_at = %v, want the newest message, %v", view.LastActiveAt, view.Conversations[2].LastAt)
	}

	env.wake(t, "watcher-1")
	env.postAs(t, messaging.Caller{Agent: "watcher-1", Grants: []messaging.Grant{{Channel: "#ci-main"}}}, "watcher-1", "#ci-main", "green")

	view = env.get(t, "watcher-1")
	last := view.Conversations[len(view.Conversations)-1]
	if last.Channel != "#ci-main" || !view.LastActiveAt.Equal(last.LastAt) {
		t.Fatalf("conversations = %+v, last_active_at = %v", view.Conversations, view.LastActiveAt)
	}

	if !MatchChannel("*", "#x") || MatchChannel("#ci-*", "#cd-main") || !MatchChannel("#fix-ci", "#fix-ci") {
		t.Fatal("MatchChannel")
	}
}

// woken returns which of names the runtime created or started a home for.
func (env *testEnv) woken(names ...string) []string {
	out := []string{}
	for _, name := range names {
		for _, call := range env.rt.Calls() {
			if call == "create "+name || call == "start "+name {
				out = append(out, name)
				break
			}
		}
	}

	return out
}

func TestWakeHookWakesOnlyMatchingAsleepAgents(t *testing.T) {
	ctx := context.Background()
	task42 := messaging.Caller{Task: "review-42"}

	t.Run("a message in a channel an agent reads", func(t *testing.T) {
		env := newTestEnv(t)
		env.create(t, "reviewer")
		env.create(t, "watcher")

		// Another agent's plain post is no turn (ADR 0016 item 6).
		env.postAs(t, messaging.Caller{Task: "ci-main"}, "builder", "#ci-main", "red")
		woken := env.woken("reviewer-1", "watcher-1")
		if len(woken) != 0 {
			t.Fatalf("an agent's plain post woke %q", woken)
		}

		env.postAs(t, messaging.Caller{Human: true}, "franco", "#ci-main", "red again")

		woken = env.woken("reviewer-1", "watcher-1")
		if !reflect.DeepEqual(woken, []string{"watcher-1"}) {
			t.Fatalf("woken = %q, want watcher-1 only", woken)
		}
	})

	t.Run("a message in an agent's task channel", func(t *testing.T) {
		env := newTestEnv(t)
		env.create(t, "reviewer")
		env.create(t, "reviewer")

		_, err := env.tasks.Create(ctx, nil, &tasks.CreateRequest{Name: "review-42", Brief: "Review it.", Manager: "reviewer-2"})
		if err != nil {
			t.Fatal(err)
		}
		// Creating the task posted agc's opening in #review-42, which
		// wakes nobody.
		env.api.Wait()
		woken := env.woken("reviewer-1", "reviewer-2")
		if len(woken) != 0 {
			t.Fatalf("agc's post woke %q", woken)
		}

		// The task agent's plain post does not wake its manager.
		env.postAs(t, task42, "review-42", "#review-42", "I fixed the tests.")
		woken = env.woken("reviewer-1", "reviewer-2")
		if len(woken) != 0 {
			t.Fatalf("the task agent's plain post woke %q", woken)
		}

		// Its question does.
		env.postKindAs(t, task42, "review-42b", "#review-42", "which branch?", msgmodels.KindQuestion)

		woken = env.woken("reviewer-1", "reviewer-2")
		if !reflect.DeepEqual(woken, []string{"reviewer-2"}) {
			t.Fatalf("woken = %q, want reviewer-2 only", woken)
		}
	})

	t.Run("agc's posts and an agent's own wake nobody", func(t *testing.T) {
		env := newTestEnv(t)
		env.create(t, "watcher")
		env.wake(t, "watcher-1")
		_, err := env.api.Sleep(ctx, nil, &SleepRequest{Name: "watcher-1"})
		if err != nil {
			t.Fatal(err)
		}
		before := len(env.rt.Calls())

		_, err = env.msg.PostAsSystem(ctx, "#ci-main", "Accepted by franco.")
		if err != nil {
			t.Fatal(err)
		}
		env.api.Wait()

		env.postAs(t, messaging.Caller{Agent: "watcher-1", Grants: []messaging.Grant{{Channel: "#ci-main"}}}, "watcher-1", "#ci-main", "still red")

		calls := env.rt.Calls()
		if len(calls) != before {
			t.Fatalf("calls after = %q, want none past %d", calls, before)
		}

		// Another agent's post naming it does wake it.
		env.create(t, "reviewer")
		env.wake(t, "reviewer-1")
		env.postAs(t, messaging.Caller{Agent: "reviewer-1", Grants: []messaging.Grant{{Channel: "#ci-main"}}}, "reviewer-1", "#ci-main", "@watcher-1 looked at it")

		calls = env.rt.Calls()
		if !slices.Contains(calls[before:], "start watcher-1") {
			t.Fatalf("calls = %q, want watcher-1 started", calls)
		}
	})

	t.Run("agc's delivery and accept wake the task's manager", func(t *testing.T) {
		env := newTestEnv(t)
		env.create(t, "reviewer")
		env.create(t, "reviewer")

		_, err := env.tasks.Create(ctx, nil, &tasks.CreateRequest{Name: "review-42", Brief: "Review it.", Manager: "reviewer-2"})
		if err != nil {
			t.Fatal(err)
		}
		env.api.Wait()

		_, err = env.tasks.Deliver(ctx, nil, &tasks.DeliverRequest{Name: "review-42", Summary: "Reviewed."})
		if err != nil {
			t.Fatal(err)
		}
		// The wake allocates the manager's first home, whose runtime
		// create runs in the sandbox boot: wait for the hook's wakes,
		// then for the boots they started.
		env.api.Wait()
		env.sbx.Wait()

		woken := env.woken("reviewer-1", "reviewer-2")
		if !reflect.DeepEqual(woken, []string{"reviewer-2"}) {
			t.Fatalf("woken by the delivery = %q, want reviewer-2 only", woken)
		}

		// The owner accepts while the manager sleeps: the task is done,
		// still in the manager's Reads, and "Accepted by franco." wakes it.
		_, err = env.api.Sleep(ctx, nil, &SleepRequest{Name: "reviewer-2"})
		if err != nil {
			t.Fatal(err)
		}
		env.sbx.Wait()
		before := len(env.rt.Calls())

		_, err = env.tasks.Accept(ctx, nil, &tasks.AcceptRequest{Name: "review-42", By: "franco"})
		if err != nil {
			t.Fatal(err)
		}
		env.api.Wait()
		env.sbx.Wait()

		calls := env.rt.Calls()[before:]
		if !slices.Contains(calls, "start reviewer-2") || slices.Contains(calls, "create reviewer-1") {
			t.Fatalf("calls after the accept = %q, want reviewer-2 started only", calls)
		}

		// The manager's own accept wakes nobody.
		record, err := agent.GetAgentByName(ctx, env.db, "reviewer-2")
		if err != nil {
			t.Fatal(err)
		}
		own := &msgmodels.Message{From: msgmodels.SystemName, Channel: "#review-42", Body: "Accepted by reviewer-2."}
		if msgmodels.TurnFor(own, &msgmodels.Participant{Name: record.Name, Agent: record.Home}) {
			t.Fatal("the manager's own accept is a turn for it")
		}
	})

	t.Run("a reply to an agent's question in a channel it does not read", func(t *testing.T) {
		env := newTestEnv(t)
		env.create(t, "reviewer")
		env.create(t, "watcher")
		env.wake(t, "reviewer-1")

		// The reviewer asks franco in #franco, its owner's inbox, which
		// is not in its Reads, then goes to sleep.
		home := messaging.Caller{Agent: "reviewer-1", Grants: []messaging.Grant{{Channel: "#franco"}}}
		me, err := env.msg.Join(ctx, home, "reviewer-1")
		if err != nil {
			t.Fatal(err)
		}
		question, err := env.msg.Post(ctx, home, me.ID, "#franco", "Merge it?", nil, msgmodels.KindQuestion)
		if err != nil {
			t.Fatal(err)
		}
		env.api.Wait()

		_, err = env.api.Sleep(ctx, nil, &SleepRequest{Name: "reviewer-1"})
		if err != nil {
			t.Fatal(err)
		}
		env.sbx.Wait()
		before := len(env.rt.Calls())

		franco, err := env.msg.Join(ctx, messaging.Caller{Human: true}, "franco")
		if err != nil {
			t.Fatal(err)
		}

		// franco's own post in his inbox, and the agent's own reply in its
		// thread, wake nobody.
		_, err = env.msg.Post(ctx, messaging.Caller{Human: true}, franco.ID, "#franco", "note to self", nil, "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = env.msg.Post(ctx, home, me.ID, "#franco", "Still there?", &question.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		env.api.Wait()
		env.sbx.Wait()

		calls := env.rt.Calls()
		if len(calls) != before {
			t.Fatalf("calls = %q, want none past %d", calls, before)
		}

		// franco's answer in the thread wakes the asker, and only it.
		_, err = env.msg.Post(ctx, messaging.Caller{Human: true}, franco.ID, "#franco", "Yes do it", &question.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		env.api.Wait()
		env.sbx.Wait()

		calls = env.rt.Calls()[before:]
		if !slices.Contains(calls, "start reviewer-1") || slices.Contains(calls, "create watcher-1") {
			t.Fatalf("calls after the answer = %q, want reviewer-1 started only", calls)
		}
	})

	t.Run("awake agents are left to their loop", func(t *testing.T) {
		env := newTestEnv(t)
		env.create(t, "main")
		env.wake(t, "main-1")
		before := len(env.rt.Calls())

		env.postAs(t, messaging.Caller{Human: true}, "franco", "#anything", "hi")

		calls := env.rt.Calls()
		if len(calls) != before {
			t.Fatalf("calls = %q, want none past %d", calls, before)
		}
	})
}

// homeClient talks to a home's socket as its VM would.
func homeClient(env *testEnv, home string) *msgclient.Client {
	path := filepath.Join(env.sbx.SocketDir(), home+".sock")
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", path)
		},
	}

	return &msgclient.Client{BaseURL: "http://home", HTTP: &http.Client{Transport: transport}}
}

func TestHomeSocketServesTheAgent(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.create(t, "reviewer")
	env.wake(t, "reviewer-1")
	client := homeClient(env, "reviewer-1")

	created := &tasks.TaskView{}
	err := client.CreateTask(ctx, map[string]any{"title": "Review 42", "brief": "Review it.", "manager": "someone-else"}, created)
	if err != nil {
		t.Fatal(err)
	}
	if created.Name != "review-42" || created.Manager != "reviewer-1" || created.Owner != "franco" {
		t.Fatalf("created = %+v, want managed by reviewer-1 and owned by franco", created)
	}

	got, err := client.Agent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Agent.Name != "reviewer-1" || got.Idle != "20m" || got.Turns != DefaultTurns || !reflect.DeepEqual(got.Channels, []string{"#reviewer-1", "#review-42"}) || len(got.Asked) != 0 {
		t.Fatalf("GET /agent = %+v", got)
	}

	// The home speaks as its agent, in its channels only.
	p, err := client.Join(ctx, "reviewer-1")
	if err != nil {
		t.Fatal(err)
	}
	if p.Agent != "reviewer-1" || p.Task != "" {
		t.Fatalf("participant = %+v", p)
	}

	posted, err := client.Post(ctx, p.ID, "#review-42", "Looking.", nil)
	if err != nil {
		t.Fatal(err)
	}
	if posted.Agent != "reviewer-1" {
		t.Fatalf("message agent = %q", posted.Agent)
	}

	_, err = client.Post(ctx, p.ID, "#general", "hi", nil)
	if ez.ErrorCode(err) != ez.ENOTAUTHORIZED {
		t.Fatalf("post outside its channels: %v, want ENOTAUTHORIZED", err)
	}

	// Its owner's inbox is granted, so it can ask the owner there.
	asked, err := client.Ask(ctx, p.ID, "#franco", "Merge review-42?")
	if err != nil {
		t.Fatal(err)
	}
	if asked.Kind != msgmodels.KindQuestion || asked.Agent != "reviewer-1" {
		t.Fatalf("question in #franco = %+v", asked)
	}

	// Having started a thread there, it waits on #franco for the answer
	// (ADR 0016 item 6), which it does not read.
	got, err = client.Agent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Channels, []string{"#reviewer-1", "#review-42"}) || !reflect.DeepEqual(got.Asked, []string{"#franco"}) {
		t.Fatalf("GET /agent after asking = %+v, want #franco asked", got)
	}

	// Another agent's inbox is granted too: a plain post there starts a
	// thread whose replies it waits for.
	env.create(t, "designer")

	note, err := client.Post(ctx, p.ID, "#designer-1", "The stop icon is merged.", nil)
	if err != nil {
		t.Fatalf("a plain post in another agent's inbox: %v", err)
	}
	if note.Kind != msgmodels.KindMessage {
		t.Fatalf("post in #designer-1 = %+v", note)
	}

	got, err = client.Agent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Asked, []string{"#designer-1", "#franco"}) {
		t.Fatalf("GET /agent after writing to designer-1: asked = %q, want #designer-1 and #franco", got.Asked)
	}

	_, err = env.tasks.Create(ctx, nil, &tasks.CreateRequest{Title: "Not mine", Brief: "b", Manager: "franco"})
	if err != nil {
		t.Fatal(err)
	}

	err = client.AcceptTask(ctx, "not-mine", &tasks.TaskView{})
	if ez.ErrorCode(err) != ez.ENOTAUTHORIZED {
		t.Fatalf("accept another's task: %v, want ENOTAUTHORIZED", err)
	}

	err = client.GetTask(ctx, "not-mine", &tasks.TaskView{})
	if ez.ErrorCode(err) != ez.ENOTAUTHORIZED {
		t.Fatalf("get another's task: %v, want ENOTAUTHORIZED", err)
	}

	err = client.RejectTask(ctx, "not-mine", "no", &tasks.TaskView{})
	if ez.ErrorCode(err) != ez.ENOTAUTHORIZED {
		t.Fatalf("reject another's task: %v, want ENOTAUTHORIZED", err)
	}

	read := &tasks.TaskView{}
	err = client.GetTask(ctx, "review-42", read)
	if err != nil {
		t.Fatal(err)
	}
	if read.Name != "review-42" || read.Status != "open" {
		t.Fatalf("get = %+v", read)
	}

	_, err = env.tasks.Deliver(ctx, nil, &tasks.DeliverRequest{Name: "review-42", Summary: "Reviewed."})
	if err != nil {
		t.Fatal(err)
	}

	rejected := &tasks.TaskView{}
	err = client.RejectTask(ctx, "review-42", "Check the tests too.", rejected)
	if err != nil {
		t.Fatal(err)
	}
	if rejected.Status != "open" || rejected.DeliveredAt != nil {
		t.Fatalf("rejected = %+v", rejected)
	}

	accepted := &tasks.TaskView{}
	err = client.AcceptTask(ctx, "review-42", accepted)
	if err != nil {
		t.Fatal(err)
	}
	if accepted.Status != "done" || accepted.AcceptedBy != "reviewer-1" {
		t.Fatalf("accepted = %+v", accepted)
	}

	// A done task stays in its manager's channels.
	got, err = client.Agent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Channels, []string{"#reviewer-1", "#review-42"}) {
		t.Fatalf("channels after accept = %q, want #review-42 kept", got.Channels)
	}

	err = client.Deliver(ctx, "done", nil, nil, &tasks.TaskView{})
	if ez.ErrorCode(err) != ez.EINVALID {
		t.Fatalf("deliver from a home: %v, want EINVALID", err)
	}

	err = client.Sleep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	env.sbx.Wait()

	state := env.get(t, "reviewer-1").State
	if state != StateAsleep {
		t.Fatalf("state after POST /agent/sleep = %s, want asleep", state)
	}
}

func TestMainReadsEveryChannel(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.create(t, "main")
	env.create(t, "reviewer")
	env.wake(t, "main-1")
	env.wake(t, "reviewer-1")

	_, err := env.msg.PostAsSystem(ctx, "#general", "hello")
	if err != nil {
		t.Fatal(err)
	}

	main := homeClient(env, "main-1")
	p, err := main.Join(ctx, "main-1")
	if err != nil {
		t.Fatal(err)
	}

	read, err := main.Read(ctx, "#general", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(read.Messages) != 1 {
		t.Fatalf("main read %+v", read.Messages)
	}

	_, err = main.Post(ctx, p.ID, "#somewhere-new", "routing", nil)
	if err != nil {
		t.Fatal(err)
	}

	_, err = homeClient(env, "reviewer-1").Read(ctx, "#general", 0, 10)
	if ez.ErrorCode(err) != ez.ENOTAUTHORIZED {
		t.Fatalf("reviewer read #general: %v, want ENOTAUTHORIZED", err)
	}

	if !env.api.isMain("main-1") || env.api.isMain("reviewer-1") || env.api.isMain("nobody") {
		t.Fatal("isMain")
	}
}

func TestShippedTemplatesLoad(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "agents")

	rules := knowledge.NewAPI(filepath.Join("..", "..", ".."))

	reviewer, err := LoadTemplate(dir, "Reviewer", rules)
	if err != nil {
		t.Fatal(err)
	}
	if reviewer.Harness != "claude_code" || len(reviewer.Reads) != 0 || reviewer.Instructions == "" || reviewer.Sandbox.Disk == "" {
		t.Fatalf("reviewer = %+v", reviewer)
	}

	if len(reviewer.Followed) == 0 || len(reviewer.Followed) != len(reviewer.Rules) {
		t.Fatalf("reviewer rules = %q, followed %+v", reviewer.Rules, reviewer.Followed)
	}

	main, err := LoadTemplate(dir, "main", rules)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(main.Reads, []string{"*"}) || main.Instructions == "" {
		t.Fatalf("main = %+v", main)
	}

	designer, err := LoadTemplate(dir, "designer", rules)
	if err != nil {
		t.Fatal(err)
	}
	if designer.Harness != "claude_code" || designer.Model != "claude-opus-5-5" || len(designer.Reads) != 0 || designer.Sandbox.Disk != "20G" {
		t.Fatalf("designer = %+v", designer)
	}
	if !reflect.DeepEqual(designer.Sandbox.Secrets, []string{"GITHUB_TOKEN"}) || !strings.Contains(designer.Instructions, "## When a task you manage delivers") {
		t.Fatalf("designer = %+v", designer)
	}

	// Both run three threads at once and merge from a detached worktree.
	for _, tmpl := range []*Template{reviewer, designer} {
		if tmpl.Turns != 3 {
			t.Fatalf("turns = %d, want 3", tmpl.Turns)
		}
		if !strings.Contains(tmpl.Instructions, "git checkout --detach origin/<base>") || !strings.Contains(tmpl.Instructions, "git push origin HEAD:<base>") || strings.Contains(tmpl.Instructions, "review/<task>") {
			t.Fatalf("the merge steps do not work from a detached worktree:\n%s", tmpl.Instructions)
		}
	}
}

func TestTemplateTurns(t *testing.T) {
	cases := map[int]int{0: DefaultTurns, 1: 1, 8: 8}
	for turns, want := range cases {
		got, err := Template{Turns: turns}.TurnsLimit()
		if err != nil || got != want {
			t.Errorf("turns %d: %d, %v, want %d", turns, got, err, want)
		}
	}

	for _, turns := range []int{-1, 9} {
		err := Template{Turns: turns}.Validate()
		if ez.ErrorCode(err) != ez.EINVALID || !strings.Contains(ez.ErrorMessage(err), "between 1 and 8") {
			t.Errorf("turns %d: %v, want EINVALID", turns, err)
		}
	}
}

// TestTurnForIsStoredOnTheMessage covers turn_for (ADR 0016 item 6): the
// wake hook's turn computation names, on the stored message and the one
// the post returns (and publishes), the agents it is a turn for.
func TestTurnForIsStoredOnTheMessage(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	env.create(t, "designer")
	env.create(t, "reviewer")
	env.wake(t, "designer-1")
	env.wake(t, "reviewer-1")

	franco, err := env.msg.Join(ctx, messaging.Caller{Human: true}, "franco")
	if err != nil {
		t.Fatal(err)
	}
	designer := messaging.Caller{Agent: "designer-1", Grants: []messaging.Grant{{Channel: "#designer-1"}, {Channel: "#franco"}}}
	designerP, err := env.msg.Join(ctx, designer, "designer-1")
	if err != nil {
		t.Fatal(err)
	}
	reviewer := messaging.Caller{Agent: "reviewer-1", Grants: []messaging.Grant{{Channel: "#designer-1"}}}
	reviewerP, err := env.msg.Join(ctx, reviewer, "reviewer-1")
	if err != nil {
		t.Fatal(err)
	}

	// stored reads m back as franco does over GET /api/msg/read.
	stored := func(m *msgmodels.Message) []string {
		t.Helper()
		env.api.Wait()
		env.sbx.Wait()

		messages, err := env.msg.Read(ctx, messaging.Caller{Human: true}, m.Channel, m.ID-1, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) != 1 || messages[0].ID != m.ID {
			t.Fatalf("read = %+v, want message %d", messages, m.ID)
		}
		if !reflect.DeepEqual(messages[0].TurnFor, m.TurnFor) {
			t.Fatalf("read turn_for = %q, posted %q", messages[0].TurnFor, m.TurnFor)
		}

		return messages[0].TurnFor
	}

	// A person's post in the agent's inbox.
	hello, err := env.msg.Post(ctx, messaging.Caller{Human: true}, franco.ID, "#designer-1", "hello", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	got := stored(hello)
	if !reflect.DeepEqual(got, []string{"designer-1"}) {
		t.Fatalf("a person's post: turn_for = %q, want designer-1", got)
	}

	// The agent's own post.
	own, err := env.msg.Post(ctx, designer, designerP.ID, "#designer-1", "on it", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	got = stored(own)
	if len(got) != 0 {
		t.Fatalf("the agent's own post: turn_for = %q", got)
	}

	// agc's plain post.
	plain, err := env.msg.PostAsSystem(ctx, "#designer-1", "Note from agc.")
	if err != nil {
		t.Fatal(err)
	}
	got = stored(plain)
	if len(got) != 0 {
		t.Fatalf("agc's plain post: turn_for = %q", got)
	}

	// Another agent's plain post in the agent's inbox is said to it.
	other, err := env.msg.Post(ctx, reviewer, reviewerP.ID, "#designer-1", "looks fine", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	got = stored(other)
	if !reflect.DeepEqual(got, []string{"designer-1"}) {
		t.Fatalf("another agent's plain post in its inbox: turn_for = %q, want designer-1", got)
	}

	// Elsewhere, in a channel the agent reads, another agent's plain post
	// is a turn only in a thread the agent already answered in.
	env.create(t, "watcher")
	watcher := messaging.Caller{Agent: "watcher-1", Grants: []messaging.Grant{{Channel: "#ci-main"}}}
	watcherP, err := env.msg.Join(ctx, watcher, "watcher-1")
	if err != nil {
		t.Fatal(err)
	}
	reviewerCI := messaging.Caller{Agent: "reviewer-1", Grants: []messaging.Grant{{Channel: "#ci-main"}}}

	red, err := env.msg.Post(ctx, reviewerCI, reviewerP.ID, "#ci-main", "the build is red", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	got = stored(red)
	if len(got) != 0 {
		t.Fatalf("another agent's plain post in a channel it reads: turn_for = %q", got)
	}

	still, err := env.msg.Post(ctx, reviewerCI, reviewerP.ID, "#ci-main", "still red", &red.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	got = stored(still)
	if len(got) != 0 {
		t.Fatalf("a plain reply in a thread it is not in: turn_for = %q", got)
	}

	_, err = env.msg.Post(ctx, watcher, watcherP.ID, "#ci-main", "looking at the runner", &red.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	green, err := env.msg.Post(ctx, reviewerCI, reviewerP.ID, "#ci-main", "green again", &red.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	got = stored(green)
	if !reflect.DeepEqual(got, []string{"watcher-1"}) {
		t.Fatalf("a plain reply in a thread it answered in: turn_for = %q, want watcher-1", got)
	}

	// Naming it makes it a turn.
	named, err := env.msg.Post(ctx, reviewer, reviewerP.ID, "#designer-1", "@designer-1 looks fine", &hello.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	got = stored(named)
	if !reflect.DeepEqual(got, []string{"designer-1"}) {
		t.Fatalf("another agent's post naming it: turn_for = %q, want designer-1", got)
	}

	// A reply in a thread the agent started, in a channel it does not read.
	question, err := env.msg.Post(ctx, designer, designerP.ID, "#franco", "Blue or green?", nil, msgmodels.KindQuestion)
	if err != nil {
		t.Fatal(err)
	}
	got = stored(question)
	if len(got) != 0 {
		t.Fatalf("the agent's question: turn_for = %q", got)
	}

	answer, err := env.msg.Post(ctx, messaging.Caller{Human: true}, franco.ID, "#franco", "Green", &question.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	got = stored(answer)
	if !reflect.DeepEqual(got, []string{"designer-1"}) {
		t.Fatalf("a reply in its thread: turn_for = %q, want designer-1", got)
	}

	// Several agents, in name order, asleep or awake: the main agent reads
	// every channel.
	env.create(t, "main")
	both, err := env.msg.Post(ctx, messaging.Caller{Human: true}, franco.ID, "#designer-1", "both of you", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	got = stored(both)
	if !reflect.DeepEqual(got, []string{"designer-1", "main-1"}) {
		t.Fatalf("turn_for = %q, want designer-1 and main-1", got)
	}
}
