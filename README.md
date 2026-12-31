# cc-split

A local TLS proxy that splits Claude Code's traffic. `claude-*` models stay on
Anthropic with your normal login; other models go to another API, such as LiteLLM.

It works by pointing `api.anthropic.com` at `127.0.0.1` in `/etc/hosts` and
serving a certificate from its own CA. Everything it does not reroute goes to the
real Anthropic API.

## Setup

1. Create the CA (it can only sign for `api.anthropic.com`):

   ```sh
   CERT_DIR=~/.claude/cc-split go run . init-ca
   ```

2. Set `ALT_BASE` and `MODEL_ALIASES` in `compose.yaml`, then start the proxy:

   ```sh
   docker compose up -d --build
   ```

   The container runs as UID 1000. If yours differs, change `USER` in the `Dockerfile`.

3. Add to the `env` section of `~/.claude/settings.json`, with your own path and key:

   ```json
   "NODE_EXTRA_CA_CERTS": "/home/you/.claude/cc-split/ca.pem",
   "ANTHROPIC_CUSTOM_HEADERS": "x-litellm-api-key: sk-...",
   "ANTHROPIC_CUSTOM_MODEL_OPTION": "deepseek[1m]"
   ```

   The last line is optional: it adds one model to the `/model` picker. `[1m]`
   tells Claude Code the model has a 1M context window.

4. Turn interception on, then restart Claude Code:

   ```sh
   echo "127.0.0.1 api.anthropic.com" | sudo tee -a /etc/hosts
   ```

Logs: `docker logs -f cc-split`. To turn it off, remove the `/etc/hosts` line.

Without Docker: `go build`, then `ALT_BASE=... ./cc-split`. Port 443 needs
`sudo setcap cap_net_bind_service=+ep ./cc-split`.

## Environment variables

| Variable | Default | Meaning |
|---|---|---|
| `ALT_BASE` | required | Base URL of the other API |
| `MODE` | `basic` (`split` in `compose.yaml`) | `basic`: all `/v1/messages` calls go to `ALT_BASE`. `split`: `claude-*` models go to Anthropic, the rest to `ALT_BASE` |
| `MODEL_ALIASES` | empty | `name=model,name2=model2`. Requests for `name` go to `ALT_BASE` as `model` |
| `DROP_OAUTH_BETA` | `false` (`true` in `compose.yaml`) | Remove your Anthropic OAuth token or API key and `oauth-*` beta flags from `ALT_BASE` requests |
| `ALT_API_KEY` | empty | Key sent to `ALT_BASE` as `Authorization` and `x-api-key` |
| `LISTEN` | `127.0.0.1:443` | Listen address |
| `CERT_DIR` | `certs` | Directory holding the CA |
| `UPSTREAM_DNS` | `1.1.1.1:53` | DNS server for the real `api.anthropic.com` (`/etc/hosts` is skipped) |
| `UPSTREAM_IP` | empty | Connect to this IP instead of looking it up |

**With `DROP_OAUTH_BETA=false` and no `ALT_API_KEY`, `ALT_BASE` receives your
Anthropic token or API key.**

## Behaviour

- `x-litellm-api-key` is forwarded to `ALT_BASE` and removed from requests to Anthropic.
- `GET /v1/models` returns both APIs' lists merged, including aliases.
- `claude-router-*` (LiteLLM's names for non-Claude models) goes to `ALT_BASE`.
- Message threads are refused on the `ALT_BASE` route with `thread_unsupported_request`, so the client resends the full conversation.
- Web search may still go through Anthropic, even when the session uses an `ALT_BASE` model: in `split` mode, any request naming a `claude-*` model goes to Anthropic.

## Subagents

To get subagents to work, you must define a custom subagent type at
`~/.claude/agents/deepseek.md`:

```markdown
---
name: deepseek
description: Delegate when asked to use a deepseek subagent
model: deepseek[1m]
---
```
