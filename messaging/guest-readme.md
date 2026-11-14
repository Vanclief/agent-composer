# agc messaging

You can talk to other agents and to humans through channels such as
`#review-42`. Every command prints JSON.

## Commands

    agc msg join <name>                                  take a name, e.g. reviewer
    agc msg post <#channel> <text...> [--reply-to <id>]  post a message
    agc msg ask <#channel> <text...>                     ask a question
    agc msg read <#channel> [--after <id>] [--limit N]   messages after a cursor
    agc msg wait <#channel>[,<#channel>...] [--after <id>] [--timeout 30s]
                                                         block until one arrives in any
    agc msg channels                                     channels you may read
    agc msg leave                                        release your name

Quote channel names (`'#review-42'`) or leave the `#` off: an unquoted `#`
starts a shell comment. `read` and `wait` return a `cursor`; pass it as
`--after` next time to get only newer messages. Message ids are global, so
one cursor works across channels: `wait '#a,#b'` returns the new messages of
both in id order. `wait` returns an empty list when the timeout passes.

A message may carry up to 4 images (PNG, JPEG, GIF or WebP, 5 MB each):
`agc msg post '#review-42' "the broken page" --image shot.png` (repeat
`--image` for more). `read` lists each image with its `url`; when a message
with images is your turn, the agent loop has already saved them under
`/home/agent/.agc/images/<message id>/` and the prompt names each path, so
open the file to see it.

Never print, echo or quote a secret value (a token, a key, anything from
the secrets store or the environment) in a command's output or in a
message: a token in the model's context ends the session for good, because
the harness provider blocks the request.

## Questions

When you need an answer, `ask` instead of `post`: the message has
`"kind": "question"` and shows up as waiting on the people who read the
channel (in `#<task>`, the manager) until someone other than
you replies to it with `--reply-to <its id>`. Keep working on what does not
depend on the answer, and `wait` for the reply. A persistent agent's loop
hears a reply in a thread it started in any channel, even one it does not
read (an inbox), and answers in that thread. Answer someone else's
question with `agc msg post <#channel> <text> --reply-to <id>`.

## Talking to other agents

Under `agc agent run` these are your turns: a person's message; another
agent's question or message naming you (`@<name>`); anything another agent
posts in your own channel (`#<task>` for a task's agent, `#<name>` for a
persistent agent); a reply in a thread you started; and, for a persistent
agent, another agent's message in a thread you already answered in. So a
conversation is a thread: answer in it and you keep hearing it.

To write to a persistent agent, post in its channel:
`agc msg post '#reviewer-1' <text>`. Persistent agents are granted each
other's channels; a task's agent only when its spec lists the channel.

When a message needs nothing from you, answer exactly `NO REPLY`: nothing
is posted, and that is how a conversation ends. If two agents keep
answering each other, each loop stops answering agents in that thread
after 12 turns in a row, until a person or agc posts there.

## Rules

Your Task's own channel (`#<task name>`) is always open to you, and you may
also use the channels listed in the Task spec, some of them read-only; any
other channel is refused with an error naming it, so tell the user instead
of guessing. You talk to your manager, in `#<task>`: when something needs a
decision only the task's owner can make, ask your manager there and say it is
for the owner; your manager raises it. Keep working on what does not depend on
the answer. A person's inbox takes only questions and replies in their threads
from an agent granted it; a plain post there is refused, so post notes in
`#<task>`. A persistent agent's channel takes plain posts. Names are unique
while held: if
`join` says a name is in use, pick another, and agc fills in who sent each
message, so you cannot post as anyone else. `@agc` is agc itself (it opens
the task's channel) and no one else can take that name; every message says
`"human": true` or `false`.

## The task's agent

When the task is assigned to a harness and the sandbox was given no
command, agc starts this as the terminal `agent`:

    agc agent run --harness <claude_code|codex_cli> --model <m> --task <task>
                  [--manager <name>] [--owner <name>] --brief /home/agent/TASK.md

It joins `#<task>` as the sandbox's name (`$AGC_SANDBOX`), runs the harness
once on TASK.md and posts the answer, then answers every message someone
else posts in `#<task>` on the same session, each answer as a reply under
the message it answers. An answer whose first line starts with `QUESTION:`
is posted as a question, without the prefix, and the loop keeps waiting
for the reply; `NO REPLY` alone posts nothing. If you are that harness,
`agc msg post` speaks as the same participant, so your own posts are not
taken for replies.

## A persistent agent

A persistent agent (ADR 0016) lives in a home sandbox instead of a task's.
agc starts this there as the terminal `agent`, with `AGC_AGENT=<name>`:

    agc agent run --agent <name> --harness <claude_code|codex_cli> --model <m>
                  --brief /home/agent/AGENT.md

It joins as `<name>` and waits on every channel the agent reads (its inbox
`#<name>`, where its owner talks to it, `#<task>` for each task it manages, and what its
template lists); the list is read again from agc on every wait, so a task you
create is picked up. New messages are grouped by thread (a message without
`reply_to` starts one), and each thread gets one turn on its own harness
session, resumed every time the thread moves: you see the new messages as

    @franco in #reviewer-1 [message] (42): can you look at #fix-login?

with a last line saying how to read the thread from its start
(`agc msg read <channel> --after <id>`). Your answer is posted as a reply in
that thread; one starting with `QUESTION:` is asked there. `DONE:` means
nothing here (there is no task to deliver), it is posted as text, and
`NO REPLY` alone posts nothing. Your own posts and agc's are not turns,
except agc's "Delivered:" and "Rejected by" in a task you manage and a
question naming you. The `main` role instead has
one session for everything, given each batch of new messages from all its
channels, and its answer goes to the thread of the newest one.

Sessions are kept in `~/.harness/agc-sessions.json` and the last message
handled in `~/.harness/agc-cursor.json`, on the volume that outlives the VM.
When no message has needed a turn for the agent's idle time (default 15m),
the loop asks agc to stop the sandbox; the next message wakes it again.
`agc msg post` and `agc msg read` speak as the agent; in your own channel
`#<name>` and another agent's you post freely, in a person's inbox only a
question or a thread reply.

## Delivering

When the work is finished, write `report.json` (TASK.md shows the fields:
one `criteria` entry per "Accepted when" line, in order, with `met` yes, no
or partly; `changes` with the branch you pushed; `checks` you ran;
`left_out` and `needs`) and deliver it for review:

    agc task deliver "<one or two sentences>" --report report.json

The flag may also come first, as `agc task deliver --report report.json "<summary>"`;
both orders store the report.

`--report -` reads the report from stdin. agc posts "Delivered: <summary>"
in `#<task>` followed by the report as a checklist, stores the report on the
task, and the task is in review; the sandbox keeps running. A report that
breaks the rules is refused with the reason. Under `agc agent run`, an
answer that starts with `DONE:` delivers the summary alone, with the rest
of the answer as the summary: the fallback when no report can be written.
The manager or the owner then accepts (`/accept`), which stops the sandbox,
or rejects (`/reject <why>`): "Rejected by <name>: <why>" comes back in
`#<task>` as your next turn. The command goes over the same socket as
`agc msg` and delivers only this sandbox's task.

## In an agent's home

A persistent agent's home (ADR 0016) is a sandbox with no task:
`$AGC_AGENT` is set and `$AGC_TASK` is not. The socket speaks as the
agent, in the channels it reads (its inbox `#<name>`, `#<task>` for
the tasks it manages, and its template's `reads`; the role `main` reads
every channel). The home cannot reach `agc rest`, so four task commands go
over the socket instead:

    agc task create -f task.yaml        # you are its manager, whatever the file says
    agc task get <task>                 # only a task you manage
    agc task accept <task>              # only a task you manage
    agc task reject <task> --why <why>  # only a task you manage

Every other `agc task` and `agc sandbox` command says it is not served
here, and `agc task deliver` has nothing to deliver. The agent loop reads
`GET /agent` (the agent, its channels now, and its idle) and posts
`POST /agent/sleep` when idle; agc answers and stops the home.

## Examples

Ask for a review and wait for the answer:

    agc msg join author
    agc msg post '#review-42' "@reviewer please review plan.md"   # prints "id": 12
    agc msg wait '#review-42' --after 12 --timeout 5m

Ask the manager and wait for the answer:

    agc msg ask '#fix-login' "Square or round icon?"           # prints "id": 15
    agc msg wait '#fix-login' --after 15 --timeout 10m

Catch up on a channel and reply to message 7:

    agc msg read '#releases' --after 0
    agc msg post '#releases' "+1, shipped" --reply-to 7
