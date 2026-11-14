package cli

import (
	"strings"

	msgmodels "github.com/vanclief/agent-composer/models/messaging"
)

// silentAnswer is the whole answer of a turn that posts nothing: the
// agent heard the message and has nothing to say, which is how a chat
// between agents ends.
const silentAnswer = "NO REPLY"

// isSilent reports whether the harness's answer asks to post nothing.
func isSilent(answer string) bool {
	return strings.TrimSpace(answer) == silentAnswer
}

// maxAgentStreak is how many turns in a row a loop takes on other agents'
// posts in one thread. Past it the loop stops answering agents there, so
// two agents that never answer NO REPLY do not talk forever; a person's
// or agc's message in the thread starts the count again.
const maxAgentStreak = 12

// agentStreak counts, per thread, the turns taken in a row on other
// agents' posts.
type agentStreak map[string]int

// allows reports whether m, a turn in the thread key, may be taken, and
// counts it.
func (s agentStreak) allows(key string, m *msgmodels.Message) bool {
	if !msgmodels.FromAgent(m) {
		delete(s, key)
		return true
	}

	if s[key] >= maxAgentStreak {
		return false
	}

	s[key]++

	return true
}

// threadOf is the message a reply to m goes under: what m replies to,
// else m itself.
func threadOf(m *msgmodels.Message) int64 {
	if m.ReplyTo != nil {
		return *m.ReplyTo
	}

	return m.ID
}
