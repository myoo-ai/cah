<!-- markdownlint-disable no-inline-html -->
# cah

<h1 align="center"><samp>
μ&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;<br>
&nbsp;\&nbsp;&nbsp;&nbsp;&nbsp;<br>
&nbsp;&nbsp;🐄💨
</samp></h1>

[μ-cah](https://github.com/myoo-ai/cah), the central agent hub, starts AI agents when something happens, for example when a monitoring email arrives. Each agent works in an isolated directory, its box. It connects only to the MCP servers and hosts its configuration lists.

See <https://github.com/myoo-ai> for the whats and whys.

## How it works

```mermaid
flowchart LR
  trigger["Trigger: a poll, a timer or a webhook"] --> hub
  subgraph hub["cah"]
    run["Run: the conversation with the model"]
    box["Box: workspace, outputs, memory"]
    run --> box
  end
  run -- "agent token" --> mcp["MCP servers, such as witmail"]
  box -- "allowed hosts only" --> proxy["Proxy"] --> host["Servers the agent may reach"]
  run --> model["Model API"]
```

A trigger calls a tool of an MCP server on a schedule and starts a run for each new item of the result, such as each new alert in a mailbox. A run gets a fresh box with directories for its work, its outputs, its memory and a home directory. The agent's commands run in the box under bubblewrap on Linux or Seatbelt on macOS. They see the box and the system's programs, but not the host's home directories or the hub's own files. They have no network unless the agent lists hosts, and then a proxy lets them connect to those hosts only and logs every attempt.

When the run ends, cah deletes the box and keeps `outputs/` with the run and `memory/` for the agent's next run. The web pages show each run's transcript and network log while it runs and afterwards.

cah calls the model itself, so API keys are never copied into a box. Agents call MCP servers through cah too, each with a token of its own. A token made with the [myoo MCP framework](https://github.com/myoo-ai/mcp-framework) has a scope that limits the agent to the tools its task needs. cah can narrow it further by fixing arguments, so the monit example can add a note only to the alert that started its run.

## Lethal trifecta

cah refuses to start a run whose agent reads private data and untrusted content and can send data out, because that content can tell it to send the data out ([Simon Willison](https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/)). Servers built with the framework mark each tool's part of the trifecta in `_meta.trifecta`, and cah adds what the agent's files, network hosts, webhooks and subagents expose. `cah check` and the agents page show the reasons. Split such work over an agent that reads and an agent that acts on its result, or set `allow_trifecta` on the agent. Hosts under `trusted_hosts` don't count as external.

## Installation

```prompt
Can you install https://github.com/myoo-ai/cah on this server and set up a first agent with me?
```

Build with Go 1.27 or newer, or download a binary from the [releases page](https://github.com/myoo-ai/cah/releases/latest). On Linux cah needs bubblewrap (`apt install bubblewrap`). Ubuntu 24.04 and newer restrict user namespaces with AppArmor, and allow them to `/usr/bin/bwrap` through the `bwrap-userns-restrict` profile, so `cah doctor` should pass as an ordinary user. Run cah as a user of its own, never as root.

## Configuration

`hub.yml` lists the models, the MCP servers and the tokens of people. [`examples/`](examples) has a complete setup with the monit agent.

```yaml
listen: 127.0.0.1:8740
data: /var/lib/cah
models:
  default:
    provider: openai          # the Chat Completions API, also OpenRouter; or anthropic
    base_url: https://openrouter.ai/api/v1
    model: anthropic/claude-sonnet-5.5
    key_env: OPENROUTER_API_KEY
servers:
  witmail:
    url: https://mail.example.com/api/mcp
tokens:
  - name: kevin
    hash: ...                 # cah token kevin
```

Each agent is a directory under `agents/` with an `agent.yml`, its instructions and an optional `workspace/` that is copied into every box.

| Key | Meaning |
| --- | --- |
| `tools` | `files` reads and writes files of the box, `bash` runs commands in it |
| `network` | hosts the commands may connect to, as `host`, `host:port` or `*.domain`, on ports 80 and 443 unless a port is given |
| `files` | host files copied into the box, such as an SSH key and `known_hosts` |
| `servers` | MCP servers with the environment variable of the agent's token, the tools to offer, `pin` for fixed arguments and `hold` for tools that wait for a person's approval on the hub's pages |
| `subagents` | agents this one may start with a task, through the `dispatch_agent` tool |
| `triggers` | `every` for a timer, `poll` to call a tool and start a run per new item, `webhook` for `POST /hooks/<agent>/<trigger>`, and `input`, a template over the item that becomes the task |
| `max_turns`, `max_tokens`, `timeout` | limits of one run |

ssh in a box goes through the proxy, so an agent with `host:22` in `network` can log in to that host and nowhere else.

## Commands

```bash
cah serve           # triggers, the web pages on listen, and the MCP endpoint at /mcp
cah run AGENT TASK  # one run in the foreground, while no cah serve uses the data directory
cah check           # validates the configuration and prints each agent's exposure
cah doctor          # runs escape probes in the sandbox
cah token NAME      # a token for the web pages and /mcp, and the hash for hub.yml
```

The web pages and `POST /hooks/...` take a token with the scope `*`. `/mcp` takes any token of `hub.yml` and offers the tools its scope allows, so a person's harness can start runs and read their results.

## Limits

- Commands in a box run as the hub's user with the host's programs. bubblewrap gives them namespaces of their own, and Seatbelt denies reads outside the allowed paths. Neither limits CPU or memory, so run cah under a systemd unit with `MemoryMax` and `CPUQuota`.
- Files copied into a box are readable by the agent. Give it credentials that can do no more than its task, such as an account that can only read logs.
- Approvals and the queue of runs are kept in memory. A restart fails the runs in progress, and the next poll doesn't repeat their items.
