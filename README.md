# Agent Fleet

Custom Mattermost-based agent orchestration system.

## Stack

| Component | Language | Role |
|-----------|----------|------|
| **Router Bot** | Go (`router/main.go`) | Bridges Mattermost WebSocket events to agent HTTP endpoints |
| **fleet_agent.py** | Python | Runs on each agent machine, receives HTTP POSTs, injects into OpenClaw |
| **Mattermost** | — | Chat UI, DM channels as the control plane |
| **OpenClaw** | Node.js | AI agent runtime (model, tools, memory, session management) |

## Architecture

```
Mattermost ──WebSocket──→ Router Bot ──HTTP──→ fleet_agent.py ──subprocess──→ openclaw agent
```

The Router Bot listens for Mattermost WebSocket events. When a message is posted in a DM channel whose name matches an agent's pattern, the router POSTs to the fleet_agent's HTTP endpoint. The fleet_agent runs `openclaw agent --local --agent main --session-id <unique> --message "<msg>" --json --timeout 1800` to inject the message into the OpenClaw agent runtime. The response flows back through the chain.

## Deploy

```bash
cd /opt/agentfleet && docker compose up -d
```

Each agent runs fleet_agent.py as a systemd service.

## Repo contents

- `router/` — Go HTTP server with WebSocket gateway, registration API, worker pool
- `reports/` — Bug reports from the development session
- `hook-up-agent-to-dashboard.md` — Step-by-step guide for adding new agents
- `bug-fix-agent-fleet-delivery.md` — Bug fixes applied during development
