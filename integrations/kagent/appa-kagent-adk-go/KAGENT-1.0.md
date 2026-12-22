# The kagent 1.0 port

This branch (`kagent-1.0`, from OpenAPPA v0.50.0) runs the Go plugin on
kagent 1.0.1. `main` stays a mirror of
[archestra-ai/OpenAPPA](https://github.com/archestra-ai/OpenAPPA). Only
this directory is ported; `VERIFICATION.md` and `../IMPLEMENTATION.md`
still describe the upstream versions.

Image: `ghcr.io/arconsis/appa-kagent-adk-go:v0.50.0-kagent-1.0.1-r4`
(amd64, arm64). It is kagent's `golang-adk:1.0.1` with `/app` replaced.
Pin it by digest; the version tag moves with this branch.

## Settings

Set these on the agent's container.

| Variable | Meaning |
|---|---|
| `APPA_ENABLED` | `true` turns the gate on. Unset or `false` runs the stock runtime, **without any protection**. Any other value refuses the start. |
| `APPA_RUNTIME_URL` | Base URL of the `appa-runtime`. Required while the gate is on. |
| `APPA_SESSION_PRINCIPAL` | `wire` sends the kagent user as the session's principal. Set it only together with the same value on the runtime. The user must then be an email address, or the runtime refuses the session. The name is only as trustworthy as kagent's own authentication; kagent's default lets the client name any user. Default `none`. |
| `APPA_KAGENT_OPENAI_REASONING_EFFORT` | Fills `reasoning_effort` where the model config leaves it unset. |
| `APPA_GUIDE`, `APPA_GUIDE_MCP_URL` | Upstream's policy-writing agent. Not tested on kagent 1.0. |

## What differs from upstream

- A conversation is identified by its public A2A context id. kagent 1.0
  gives every conversation the same native session id, so all agents
  would share one history in the runtime.
- The user is sent only with `APPA_SESSION_PRINCIPAL=wire`. The runtime's
  default refuses a session that names one.
- Tool calls the model makes in one turn run in parallel. Each call and
  its result carry an id of the plugin (`call_id`), which the runtime
  needs to tell open calls apart. The policy still decides about each
  call. Upstream's Go plugin sends no id, so the runtime admits one call
  at a time and refuses the others (`outstanding_call`).
- MCP servers are merged per URL, because kagent 1.0 lists a server twice
  when only some of its tools need approval.
- `requireApproval` on the Agent asks before the policy decides, so a
  person may approve a call that the policy then blocks. If the policy
  needs a human approval for the same tool, both ask, and the Agent asks
  again for the repeated call. Use one of the two per tool.

## Limits

- An agent that uses subagents, remote agents, stdio MCP servers, skills,
  plugins, memory, context compaction or structured output is refused at
  startup.
- The builtin tools (`bash`, `read_file`, `write_file`, ...) are gated
  too. A policy without a rule for them blocks them. Their policy names
  are `host/kagent/<name>`. The file tools reach every path the agent's
  process can: its config, its tokens and the conversation database.
- Without its runtime, an agent refuses every run. So does a conversation
  the runtime no longer knows, for example after a restart without a
  volume, and one forked from a kagent checkpoint.
- `/hook` on the runtime has no authentication. Whoever reaches it can
  answer for an agent, including approvals. Do not allow `bash` to an
  agent that can reach the runtime. The runtime chart's default
  `networkPolicy.ingress` selects the agent pods of kagent 0.10; set it
  to the Substrate worker pods. Every agent on those workers can then
  reach `/hook`.
- The model reads the full result of an MCP Apps tool. Stock kagent
  replaces it with a short notice.

## Tests

```bash
docker build -t appa-kagent-adk-go:test .
APPA_TEST_RUNTIME_IMAGE=ghcr.io/archestra-ai/appa-runtime:v0.50.0 \
APPA_TEST_IMAGE=appa-kagent-adk-go:test go test ./...
```

Without the two variables the tests against the real runtime and the
built image are skipped.
