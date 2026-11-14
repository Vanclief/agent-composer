package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vanclief/ez"

	"github.com/vanclief/agent-composer/messaging"
	"github.com/vanclief/agent-composer/messaging/httpapi"
	msgmodels "github.com/vanclief/agent-composer/models/messaging"
)

// fakeHarness records every turn and answers "answer N" on session s1,
// or the scripted answer for turn N when there is one.
type fakeHarness struct {
	turns   []string
	answers map[int]string
}

func (h *fakeHarness) Run(ctx context.Context, prompt string, session string) (string, string, error) {
	h.turns = append(h.turns, session+"|"+prompt)

	answer, ok := h.answers[len(h.turns)]
	if ok {
		return answer, "s1", nil
	}

	return fmt.Sprintf("answer %d", len(h.turns)), "s1", nil
}

// fakeMessenger serves scripted batches to Wait, one per call, and records
// joins, posts, waits and leaves. When the script runs out it cancels the
// loop's context.
type fakeMessenger struct {
	script [][]msgmodels.Message
	cancel context.CancelFunc
	taken  map[string]bool
	joined []string
	posts  []string
	// replies is what each post replied to, 0 for none.
	replies []int64
	// asked records questions; askErr fails them.
	asked  []string
	askErr error
	// delivered records deliveries; deliverErr fails them.
	delivered  []string
	deliverErr error
	waits      []int64
	left       bool
	nextID     int64
	lastIDs    map[string]int64
}

func (m *fakeMessenger) Join(ctx context.Context, name string) (*msgmodels.Participant, error) {
	m.joined = append(m.joined, name)
	if m.taken[name] {
		return nil, ez.New(ez.ECONFLICT, "name @"+name+" is already in use", nil)
	}

	return &msgmodels.Participant{ID: "me", Name: name, Task: "fix-login"}, nil
}

func (m *fakeMessenger) Leave(ctx context.Context, participantID string) (*httpapi.LeaveResponse, error) {
	m.left = true

	return &httpapi.LeaveResponse{ParticipantID: participantID, Left: true}, nil
}

func (m *fakeMessenger) Post(ctx context.Context, participantID, channel, body string, replyTo *int64) (*msgmodels.Message, error) {
	m.nextID++
	m.posts = append(m.posts, channel+" "+participantID+": "+body)

	reply := int64(0)
	if replyTo != nil {
		reply = *replyTo
	}
	m.replies = append(m.replies, reply)

	return &msgmodels.Message{ID: m.nextID, Channel: channel, ParticipantID: participantID, Body: body}, nil
}

func (m *fakeMessenger) Ask(ctx context.Context, participantID, channel, body string) (*msgmodels.Message, error) {
	if m.askErr != nil {
		return nil, m.askErr
	}

	m.nextID++
	m.asked = append(m.asked, channel+" "+participantID+": "+body)

	return &msgmodels.Message{ID: m.nextID, Channel: channel, ParticipantID: participantID, Body: body, Kind: msgmodels.KindQuestion}, nil
}

func (m *fakeMessenger) Deliver(ctx context.Context, summary string, report json.RawMessage, files map[string][]byte, out any) error {
	if m.deliverErr != nil {
		return m.deliverErr
	}

	m.delivered = append(m.delivered, summary)

	return nil
}

func (m *fakeMessenger) Wait(ctx context.Context, channel string, after int64, timeout time.Duration) (*httpapi.MessagesResponse, error) {
	m.waits = append(m.waits, after)

	if len(m.script) == 0 {
		m.cancel()
		return nil, ez.New(ez.EUNAVAILABLE, "script is over", ctx.Err())
	}

	batch := m.script[0]
	m.script = m.script[1:]

	return &httpapi.MessagesResponse{Messages: batch}, nil
}

func (m *fakeMessenger) Channels(ctx context.Context, archived bool) (*httpapi.ChannelsResponse, error) {
	channels := []messaging.ChannelInfo{}
	for channel, lastID := range m.lastIDs {
		channels = append(channels, messaging.ChannelInfo{Channel: channel, LastID: lastID})
	}

	return &httpapi.ChannelsResponse{Channels: channels}, nil
}

func message(id int64, from string, participantID string, body string) msgmodels.Message {
	return msgmodels.Message{ID: id, Channel: "#fix-login", From: from, ParticipantID: participantID, Body: body}
}

// fromAgc is a message agc itself posted.
func fromAgc(id int64, body string) msgmodels.Message {
	return message(id, "agc", "p-agc", body)
}

func TestAgentLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	msg := &fakeMessenger{
		cancel:  cancel,
		taken:   map[string]bool{"fix-login": true},
		nextID:  2,
		lastIDs: map[string]int64{"#fix-login": 2, "#franco": 9},
		script: [][]msgmodels.Message{
			// Its own first answer, then the manager's reply.
			{message(3, "fix-login-2", "me", "answer 1"), message(4, "orchestrator", "p-orch", "Please also add tests.")},
			// agc reports the delivery; /reject from someone who may not
			// reject is an ordinary message; the owner's /reject is not a
			// turn, agc's answer to it is.
			{
				fromAgc(5, "Delivered: added tests"),
				message(6, "tester", "p-test", "/reject nope"),
				message(7, "franco", "p-franco", "/reject the icon is hollow"),
				fromAgc(8, "Rejected by franco: the icon is hollow"),
			},
			// The owner accepts: agc's acceptance ends the loop.
			{message(9, "franco", "p-franco", " /accept\n"), fromAgc(10, "Accepted by franco."), message(11, "orchestrator", "p-orch", "never read")},
			{message(12, "orchestrator", "p-orch", "never read")},
		},
	}
	harness := &fakeHarness{answers: map[int]string{2: "DONE: added tests"}}

	var joined *msgmodels.Participant
	loop := &agentLoop{
		harness: harness,
		msg:     msg,
		task:    "fix-login",
		name:    "fix-login",
		brief:   "# Fix login\n",
		closers: map[string]bool{"orchestrator": true, "franco": true},
		joined: func(p *msgmodels.Participant) error {
			joined = p
			return nil
		},
	}

	err := loop.run(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// An earlier run still holds the sandbox's name.
	if !reflect.DeepEqual(msg.joined, []string{"fix-login", "fix-login-2"}) || joined == nil || joined.Name != "fix-login-2" {
		t.Fatalf("joined %q as %+v", msg.joined, joined)
	}

	wantTurns := []string{
		"|# Fix login\n",
		"s1|@orchestrator in #fix-login:\n\nPlease also add tests.",
		"s1|@tester in #fix-login:\n\n/reject nope",
		"s1|@agc in #fix-login:\n\nRejected by franco: the icon is hollow",
	}
	if !reflect.DeepEqual(harness.turns, wantTurns) {
		t.Fatalf("turns:\n%s", strings.Join(harness.turns, "\n---\n"))
	}

	// The DONE: answer is delivered, not posted.
	wantPosts := []string{
		"#fix-login me: answer 1",
		"#fix-login me: answer 3",
		"#fix-login me: answer 4",
	}
	if !reflect.DeepEqual(msg.posts, wantPosts) {
		t.Fatalf("posts = %q", msg.posts)
	}
	if !reflect.DeepEqual(msg.delivered, []string{"added tests"}) {
		t.Fatalf("delivered = %q", msg.delivered)
	}

	// It waits after the channel's last message, then after each batch,
	// and stops at the acceptance without reading the last batch.
	if !reflect.DeepEqual(msg.waits, []int64{2, 4, 8}) || len(msg.script) != 1 {
		t.Fatalf("waits = %v, script left %d", msg.waits, len(msg.script))
	}

	if !msg.left {
		t.Fatal("the loop did not leave")
	}
}

func TestAgentLoopPostsADeliveryThatFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	msg := &fakeMessenger{cancel: cancel, deliverErr: ez.New(ez.EINVALID, "summary is required", nil)}
	loop := &agentLoop{
		harness: &fakeHarness{answers: map[int]string{1: "DONE:"}},
		msg:     msg,
		task:    "fix-login",
		name:    "fix-login",
		brief:   "# Fix login\n",
	}

	err := loop.run(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if len(msg.posts) != 1 || msg.posts[0] != "#fix-login me: DONE:" {
		t.Fatalf("posts = %q", msg.posts)
	}
}

func TestAgentLoopAnswersHarnessFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	msg := &fakeMessenger{cancel: cancel}
	loop := &agentLoop{
		harness: failingHarness{},
		msg:     msg,
		task:    "fix-login",
		name:    "fix-login",
		brief:   "# Fix login\n",
	}

	err := loop.run(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if len(msg.posts) != 1 || msg.posts[0] != "#fix-login me: The agent's harness failed: claude failed: not logged in" {
		t.Fatalf("posts = %q", msg.posts)
	}
}

type failingHarness struct{}

func (failingHarness) Run(ctx context.Context, prompt string, session string) (string, string, error) {
	return "", "", ez.New(ez.EINTERNAL, "claude failed: not logged in", nil)
}

func TestAgentLoopAsksAQuestion(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	msg := &fakeMessenger{
		cancel: cancel,
		nextID: 2,
		script: [][]msgmodels.Message{
			{message(3, "fix-login", "me", "Square or round?"), message(4, "orchestrator", "p-orch", "Square.")},
		},
	}
	harness := &fakeHarness{answers: map[int]string{1: "QUESTION: Square or round?\nThe brief says both."}}
	loop := &agentLoop{harness: harness, msg: msg, task: "fix-login", name: "fix-login", brief: "# Fix login\n"}

	err := loop.run(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// The question is asked without its prefix, not posted, and the loop
	// keeps waiting: the answer is its next turn.
	if !reflect.DeepEqual(msg.asked, []string{"#fix-login me: Square or round?\nThe brief says both."}) {
		t.Fatalf("asked = %q", msg.asked)
	}
	if !reflect.DeepEqual(msg.posts, []string{"#fix-login me: answer 2"}) {
		t.Fatalf("posts = %q", msg.posts)
	}
	if len(harness.turns) != 2 || harness.turns[1] != "s1|@orchestrator in #fix-login:\n\nSquare." {
		t.Fatalf("turns = %q", harness.turns)
	}
}

func TestAgentLoopPostsAQuestionThatFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	msg := &fakeMessenger{cancel: cancel, askErr: ez.New(ez.EINVALID, "kind is invalid", nil)}
	loop := &agentLoop{
		harness: &fakeHarness{answers: map[int]string{1: "QUESTION: which?"}},
		msg:     msg,
		task:    "fix-login",
		name:    "fix-login",
		brief:   "# Fix login\n",
	}

	err := loop.run(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if len(msg.posts) != 1 || msg.posts[0] != "#fix-login me: QUESTION: which?" {
		t.Fatalf("posts = %q", msg.posts)
	}
}

// In #<task>, the agent's own channel, another agent's plain post is a
// turn like its question or a post naming the agent.
func TestAgentLoopAnswersAnotherAgentInItsChannel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	plain := message(3, "reviewer-1", "p-rev", "I already reviewed this delivery.")
	plain.Agent = "reviewer-1"
	naming := message(4, "reviewer-1", "p-rev", "@fix-login run git fetch")
	naming.Agent = "reviewer-1"
	question := message(5, "reviewer-1", "p-rev", "which sha?")
	question.Agent = "reviewer-1"
	question.Kind = msgmodels.KindQuestion
	person := message(6, "franco", "p-franco", "hello")
	person.Human = true

	msg := &fakeMessenger{
		cancel:  cancel,
		nextID:  2,
		lastIDs: map[string]int64{"#fix-login": 2},
		script:  [][]msgmodels.Message{{plain, naming, question, person}},
	}
	harness := &fakeHarness{}
	loop := &agentLoop{
		harness: harness,
		msg:     msg,
		task:    "fix-login",
		name:    "fix-login",
		brief:   "# Fix login\n",
		closers: map[string]bool{"reviewer-1": true, "franco": true},
	}

	err := loop.run(ctx)
	if err != nil {
		t.Fatal(err)
	}

	wantTurns := []string{
		"|# Fix login\n",
		"s1|@reviewer-1 in #fix-login:\n\nI already reviewed this delivery.",
		"s1|@reviewer-1 in #fix-login:\n\n@fix-login run git fetch",
		"s1|@reviewer-1 in #fix-login:\n\nwhich sha?",
		"s1|@franco in #fix-login:\n\nhello",
	}
	if !reflect.DeepEqual(harness.turns, wantTurns) {
		t.Fatalf("turns:\n%s", strings.Join(harness.turns, "\n---\n"))
	}
}

// An answer is a reply in the thread of the message it answers, and
// NO REPLY alone posts nothing.
func TestAgentLoopRepliesInTheThreadAndMayStaySilent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	first := message(3, "reviewer-1", "p-rev", "rebase onto the base first")
	first.Agent = "reviewer-1"
	root := int64(3)
	second := message(5, "reviewer-1", "p-rev", "thanks")
	second.Agent = "reviewer-1"
	second.ReplyTo = &root

	msg := &fakeMessenger{
		cancel:  cancel,
		nextID:  2,
		lastIDs: map[string]int64{"#fix-login": 2},
		script:  [][]msgmodels.Message{{first}, {second}},
	}
	harness := &fakeHarness{answers: map[int]string{3: " NO REPLY\n"}}
	loop := &agentLoop{harness: harness, msg: msg, task: "fix-login", name: "fix-login", brief: "# Fix login\n"}

	err := loop.run(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if len(harness.turns) != 3 {
		t.Fatalf("turns = %q, want 3", harness.turns)
	}

	wantPosts := []string{"#fix-login me: answer 1", "#fix-login me: answer 2"}
	if !reflect.DeepEqual(msg.posts, wantPosts) {
		t.Fatalf("posts = %q", msg.posts)
	}
	if !reflect.DeepEqual(msg.replies, []int64{0, 3}) {
		t.Fatalf("replies = %v, want the brief's answer at the top and the second under message 3", msg.replies)
	}
}

// Past maxAgentStreak turns in a row on agents' posts the loop stops
// answering them until a person speaks.
func TestAgentLoopStopsAnsweringAgentsAfterTheStreak(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	script := [][]msgmodels.Message{}
	for i := 0; i < maxAgentStreak+2; i++ {
		m := message(int64(10+i), "reviewer-1", "p-rev", "and another thing")
		m.Agent = "reviewer-1"
		script = append(script, []msgmodels.Message{m})
	}

	person := message(40, "franco", "p-franco", "stop that")
	person.Human = true
	again := message(41, "reviewer-1", "p-rev", "sorry")
	again.Agent = "reviewer-1"
	script = append(script, []msgmodels.Message{person}, []msgmodels.Message{again})

	msg := &fakeMessenger{cancel: cancel, nextID: 2, lastIDs: map[string]int64{"#fix-login": 2}, script: script}
	harness := &fakeHarness{}
	loop := &agentLoop{harness: harness, msg: msg, task: "fix-login", name: "fix-login", brief: "# Fix login\n"}

	err := loop.run(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// The brief, maxAgentStreak agent posts, the person, the agent again.
	want := 1 + maxAgentStreak + 2
	if len(harness.turns) != want {
		t.Fatalf("turns = %d, want %d", len(harness.turns), want)
	}
}
