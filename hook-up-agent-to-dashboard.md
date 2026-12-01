# How to Hook Up a Fresh OpenClaw Agent to the Fleet Dashboard

**Author:** Fade  
**Date:** 2026-06-26  
**File:** `/home/REDACTED/.openclaw/workspace/plans/hook-up-agent-to-dashboard.md`

---

## Table of Contents

1. [Architecture Overview](#1-architecture-overview)
2. [Prerequisites](#2-prerequisites)
3. [Deploy the Router Stack](#3-deploy-the-router-stack)
4. [Prepare the Agent Machine](#4-prepare-the-agent-machine)
5. [Write the Fleet Agent](#5-write-the-fleet-agent)
6. [Wire Up Gateway + Message Injection](#6-wire-up-gateway--message-injection)
7. [Register and Test](#7-register-and-test)
8. [Production Hardening](#8-production-hardening)
9. [Troubleshooting](#9-troubleshooting)

---

## 1. Architecture Overview

```
┌──────────────────────────────────────────────────────────┐
│ FABEAN (server)                                          │
│                                                          │
│  ┌──────────────────────────────────────────┐            │
│  │ Docker Compose Stack                      │            │
│  │  ┌──────────┐  ┌────────────┐  ┌───────┐ │            │
│  │  │PostgreSQL│  │Mattermost │  │ Router │ │            │
│  │  │   :5432  │  │  :8065    │  │ :8080  │ │            │
│  │  └──────────┘  └────────────┘  └───┬────┘ │            │
│  └──────────────────────────────────────┼──────┘            │
│                                         │HTTP              │
│  ┌──────────────────────────────────────┼──────┐            │
│  │ Agent Box (openclaw + fleet_agent)   │      │            │
│  │  ┌────────────┐  ┌───────────────┐   │      │            │
│  │  │fleet_agent │  │ OpenClaw GW   │   │      │            │
│  │  │  :9001     │──│  :18789       │   │      │            │
│  │  └────────────┘  └───────┬───────┘   │      │            │
│  │                          │           │      │            │
│  │  ┌───────────────────────▼────────┐  │      │            │
│  │  │ OpenClaw Agent (huihui_ai/     │  │      │            │
│  │  │  qwen3.5-abliterated:27b)     │  │      │            │
│  │  │  (the actual AI agent)        │  │      │            │
│  │  └────────────────────────────────┘  │      │            │
│  └──────────────────────────────────────┼──────┘            │
│                                         │                    │
│  Ollama (:11434) ◄──────────────────────┘                    │
└──────────────────────────────────────────────────────────────┘

Flow:
  User types "hi" in Mattermost DM REDACTED
  → Mattermost stores post
  → Router gateway receives "posted" WebSocket event
  → DM detection: channel name has "__" with REDACTED's MM user ID
  → Router dispatches: POST http://0.0.0.0:9001/message
  → fleet_agent.py receives POST
  → fleet_agent starts OpenClaw gateway (if not running)
  → fleet_agent runs `openclaw agent --session-id main --message "hi" --timeout 1800`
  → OpenClaw processes through LLM (30-60s)
  → Response returned to fleet_agent
  → fleet_agent returns response to router
  → Router posts "**REDACTED:** {response}" to Mattermost channel
```

---

## 2. Prerequisites

### Server Requirements
- Docker 20.10+ with Compose V2
- OpenSSL
- 8GB+ RAM, 50GB+ disk
- A running Mattermost instance or willingness to deploy one

### Agent Requirements
- OpenClaw installed and configured (agent workspace with AGENTS.md, SOUL.md, etc.)
- Ollama running with at least one model
- The agent must have at least one active session (verify: `openclaw status`)

---

## 3. Deploy the Router Stack

### 3.1 Docker Compose

Create `/opt/agentfleet/docker-compose.yml`:

```yaml
services:
  postgres:
    image: postgres:16-alpine
    environment:
      POSTGRES_DB: mattermost
      POSTGRES_USER: mmuser
      POSTGRES_PASSWORD: "REDACTED"
    volumes:
      - postgres_data:/var/lib/postgresql/data
    networks:
      - agentfleet
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U mmuser -d mattermost"]
      interval: 10s
      timeout: 5s
      retries: 5
    restart: unless-stopped

  mattermost:
    image: mattermost/mattermost-team-edition:latest
    command: ["/mattermost/bin/mattermost", "server"]
    environment:
      MM_USERNAME: mmuser
      MM_PASSWORD: "REDACTED"
      MM_DBNAME: mattermost
      MM_SQLSETTINGS_DATASOURCE: "postgres://mmuser:${DB_PASSWORD}@postgres:5432/mattermost?sslmode=disable&connect_timeout=10"
      MM_SERVICESETTINGS_SITEURL: "http://REDACTED:8065"
    volumes:
      - mattermost_config:/mattermost/config
      - mattermost_data:/mattermost/data
    networks:
      - agentfleet
    ports:
      - "8065:8065"
    depends_on:
      postgres:
        condition: service_healthy
    restart: unless-stopped

  router:
    build: ./router
    environment:
      MATTERMOST_URL: "http://mattermost:8065"
      REGISTRATION_TOKEN: "${REGISTRATION_TOKEN}"
      MM_ADMIN_EMAIL: "${MM_ADMIN_EMAIL}"
      MM_ADMIN_PASSWORD: "${MM_ADMIN_PASSWORD}"
      HOST_GATEWAY: "0.0.0.0"
      WORKER_POOL_SIZE: "${WORKER_POOL_SIZE}"
      MESSAGE_TIMEOUT_SECONDS: "${MESSAGE_TIMEOUT_SECONDS}"
      LOG_LEVEL: "${LOG_LEVEL}"
    ports:
      - "8080:8080"
      - "9090:9090"
    networks:
      - agentfleet
    depends_on:
      - mattermost
    restart: unless-stopped

networks:
  agentfleet:
    driver: bridge

volumes:
  postgres_data:
  mattermost_config:
  mattermost_data:
```

### 3.2 Router Bot Source Code

The router is a Go HTTP server. Source lives at `/home/REDACTED/projects/agentsmesh/router/`.

#### Critical files:

**`main.go`** — HTTP API, worker pool, registration, endpoint rewriting
**`gateway.go`** — Mattermost WebSocket listener, DM detection, bot message filtering

#### Configuration via environment variables:

| Variable | Default | Description |
|----------|---------|-------------|
| `MATTERMOST_URL` | `http://mattermost:8065` | Mattermost server URL |
| `REGISTRATION_TOKEN` | `REDACTED` | Token agents send to register |
| `MM_ADMIN_EMAIL` | `redacted@example.com` | Mattermost admin email (for login) |
| `MM_ADMIN_PASSWORD` | `REDACTED` | Mattermost admin password |
| `HOST_GATEWAY` | `0.0.0.0` | Docker bridge IP → rewrites agent 127.0.0.1 endpoints |
| `WORKER_POOL_SIZE` | `100` | Max concurrent agent dispatches |
| `MESSAGE_TIMEOUT_SECONDS` | `1800` | Max wait for agent response |

#### Key feature: Endpoint rewriting

When an agent registers with `127.0.0.1:9001`, the router automatically rewrites it to `0.0.0.0:9001` (the Docker bridge host IP). This is critical — without it, the router's HTTP requests to `127.0.0.1` hit the container's own loopback, not the host.

#### Key feature: Bot message filtering

The gateway filters out messages that match known bot patterns (`:robot_face:`, `:warning:`, `**`). This prevents the cascade loop where the router's own messages (thinking indicator, busy warning, agent response) get re-dispatched to the agent.

### 3.3 First-Time Setup

```bash
# 1. Create .env file
cat > /opt/agentfleet/.env << 'EOF'
DB_PASSWORD=REDACTED
REGISTRATION_TOKEN=REDACTED
MM_ADMIN_EMAIL=redacted@example.com
MM_ADMIN_PASSWORD=REDACTED
WORKER_POOL_SIZE=100
MESSAGE_TIMEOUT_SECONDS=1800
LOG_LEVEL=info
EOF

# 2. Create router directory and copy source
mkdir -p /opt/agentfleet/router
# (copy main.go, gateway.go, Dockerfile, go.mod, go.sum to /opt/agentfleet/router/)

# 3. Start the stack
cd /opt/agentfleet && docker compose up -d

# 4. Create the admin user in Mattermost
curl -X POST http://127.0.0.1:8065/api/v4/users \
  -H "Content-Type: application/json" \
  -d '{"email":"redacted@example.com","username":"admin","password":"REDACTED"}'

# 5. Verify router is healthy
curl -s http://127.0.0.1:8080/health
# Expected: {"status":"healthy","agents_registered":0,"agents_online":0,...}
```

---

## 4. Prepare the Agent Machine

### 4.1 Verify OpenClaw is Running

```bash
openclaw status
```

Verify:
- Gateway status: should show a session
- Sessions: at least 1 active session with the model you want
- The session key is visible in the Sessions table

### 4.2 Find the Session ID

The CLI needs the session ID to inject messages. Find it:

```bash
# Read sessions file
python3 -c "
import json
s = json.load(open('$HOME/.openclaw/agents/main/sessions/sessions.json'))
for key, val in s.items():
    print(f'Key: {key}')
    print(f'  sessionId: {val.get(\"sessionId\",\"?\")}')
    print(f'  Model: {val.get(\"model\",\"?\")}')
"
```

The `sessionId` field is what you pass to `--session-id`. Common values: `"main"`.

### 4.3 Install Dependencies on the Agent Machine

```bash
# Python3 should already be installed
# websocket-client for WebSocket API (alternative to CLI approach)
pip3 install websocket-client 2>/dev/null || true
```

---

## 5. Write the Fleet Agent

The fleet agent is a Python HTTP server that:
1. Listens on port 9001 for POST `/message`
2. Receives the message from the router
3. Injects it into the OpenClaw agent via the gateway
4. Returns the response

### 5.1 Complete `fleet_agent.py`

Save to the OpenClaw workspace (e.g., `/home/REDACTED/.openclaw/workspace/fleet_agent.py`):

```python
#!/usr/bin/env python3
"""
Fleet Dashboard Agent
- Listens for messages on port 9001
- Routes them to the local OpenClaw agent via gateway
- Auto-registers with the fleet router
- Auto-starts the OpenClaw gateway if not running
"""

import json
import threading
import time
import http.client
import subprocess
import os
import signal
import urllib.request
from http.server import HTTPServer, BaseHTTPRequestHandler
from datetime import datetime

# ─── Configuration ───────────────────────────────────────────
FLEET_HOST = "0.0.0.0"          # Router host
FLEET_PORT = 8080                        # Router port
REGISTRATION_TOKEN = "REDACTED"

AGENT_NAME = "REDACTED"                      # Unique name for this agent
AGENT_ROLE = "AI Assistant"
AGENT_HOST = "0.0.0.0"                   # Listen on all interfaces (Docker needs this)
AGENT_PORT = 9001

GATEWAY_PORT = 18789                     # OpenClaw gateway port
SESSION_ID = "main"                      # From sessions.json sessionId field
WORKSPACE = "/home/REDACTED/.openclaw/workspace"

# ─── Message Handler ──────────────────────────────────────────
class MessageHandler(BaseHTTPRequestHandler):
    """Handle incoming message POSTs from the fleet router"""

    def do_POST(self):
        if self.path == "/message":
            self.handle_message()
        elif self.path == "/health":
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(json.dumps({"status": "ok"}).encode("utf-8"))
        else:
            self.send_error(404)

    def handle_message(self):
        """Receive message, inject into OpenClaw agent, return response"""
        try:
            # Parse incoming message
            content_length = int(self.headers.get("Content-Length", 0))
            body = self.rfile.read(content_length)
            data = json.loads(body.decode("utf-8"))
            message = data.get("message", "")
            sender_id = data.get("sender_id", "unknown")

            print(f"\n[MESSAGE] From: {sender_id} | Msg: {message[:80]}")

            # ── Ensure OpenClaw gateway is running ──
            gw_health = f"http://127.0.0.1:{GATEWAY_PORT}/health"
            try:
                urllib.request.urlopen(gw_health, timeout=2)
            except:
                print("[GATEWAY] Starting OpenClaw gateway...")
                subprocess.Popen(
                    ["openclaw", "gateway", "--port", str(GATEWAY_PORT)],
                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL
                )
                for _ in range(20):
                    time.sleep(0.5)
                    try:
                        urllib.request.urlopen(gw_health, timeout=1)
                        print("[GATEWAY] Ready")
                        break
                    except:
                        pass

            # ── Send message to agent via gateway CLI ──
            try:
                result = subprocess.run(
                    ["openclaw", "agent", "--session-id", SESSION_ID,
                     "--message", message, "--timeout", "1800"],
                    capture_output=True, text=True, timeout=1810,
                    cwd=WORKSPACE
                )

                reply = "(no response)"
                stdout = result.stdout or ""
                # Extract response (comes after "Session terminated" if present)
                if "Session terminated" in stdout:
                    reply = stdout.split("Session terminated")[-1]
                elif stdout.strip():
                    reply = stdout.strip()
                reply = reply.replace("...killed.", "").strip()
                if not reply or reply == "---" or len(reply) < 3:
                    reply = "(no response)"

                print(f"[AGENT] Reply: {reply[:200]}")

            except subprocess.TimeoutExpired:
                print("[AGENT] Timed out after 130s")
                reply = "(agent timed out)"
            except Exception as e:
                print(f"[AGENT] Error: {e}")
                reply = f"(error: {e})"

            # ── Return response to router ──
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(json.dumps({
                "reply": reply,
                "timestamp": datetime.now().isoformat(),
                "status": "processed"
            }).encode("utf-8"))

        except Exception as e:
            print(f"[ERROR] {e}")
            self.send_error(500, str(e))


# ─── Registration ─────────────────────────────────────────────
def register_with_router():
    """Register this agent with the fleet router"""
    payload = json.dumps({
        "name": AGENT_NAME,
        "role": AGENT_ROLE,
        "endpoint": f"http://127.0.0.1:{AGENT_PORT}"
    }).encode()

    for attempt in range(10):
        try:
            conn = http.client.HTTPConnection(FLEET_HOST, FLEET_PORT, timeout=5)
            conn.request("POST", "/register", payload, {
                "Content-Type": "application/json",
                "Authorization": f"Bearer {REGISTRATION_TOKEN}"
            })
            resp = conn.getresponse()
            data = json.loads(resp.read())
            print(f"[REG] Registered: {data.get('name')} -> {data.get('endpoint')}")
            conn.close()
            return True
        except Exception as e:
            print(f"[REG] Attempt {attempt+1}/10 failed: {e}")
            time.sleep(3)
    return False


# ─── Heartbeat ────────────────────────────────────────────────
def heartbeat_loop():
    """Periodically send heartbeat to router"""
    while True:
        try:
            conn = http.client.HTTPConnection(FLEET_HOST, FLEET_PORT, timeout=5)
            conn.request("POST", "/heartbeat",
                json.dumps({"name": AGENT_NAME}).encode(),
                {"Content-Type": "application/json",
                 "Authorization": f"Bearer {REGISTRATION_TOKEN}"})
            conn.getresponse().read()
            conn.close()
        except:
            pass
        time.sleep(30)


# ─── Main ─────────────────────────────────────────────────────
def main():
    print("=" * 50)
    print(f"Fleet Agent: {AGENT_NAME}")
    print(f"Endpoint: http://{AGENT_HOST}:{AGENT_PORT}")
    print(f"Router: http://{FLEET_HOST}:{FLEET_PORT}")
    print(f"Session: {SESSION_ID}")
    print("=" * 50)

    # Register with router
    register_with_router()

    # Start heartbeat
    hb = threading.Thread(target=heartbeat_loop, daemon=True)
    hb.start()

    # Start HTTP server
    server = HTTPServer((AGENT_HOST, AGENT_PORT), MessageHandler)
    print(f"[SERVER] Listening on {AGENT_HOST}:{AGENT_PORT}")

    try:
        server.serve_forever()
    except KeyboardInterrupt:
        print("\n[SHUTDOWN]")
        server.server_close()

if __name__ == "__main__":
    main()
```

### 5.2 Key Config Values to Change Per Agent

| Variable | REDACTED value | What to change |
|----------|-----------|----------------|
| `AGENT_NAME` | `REDACTED` | Unique name per agent (must match Mattermost username) |
| `AGENT_ROLE` | `AI Assistant` | Descriptive role |
| `WORKSPACE` | `/home/REDACTED/.openclaw/workspace` | Path to the agent's OpenClaw workspace |
| `SESSION_ID` | `main` | From sessions.json `sessionId` |
| `FLEET_HOST` | `0.0.0.0` | Router server IP |

---

## 6. Wire Up Gateway + Message Injection

### 6.1 Why the Gateway is Needed

The `openclaw agent` CLI command requires the gateway to be running. Without it, the command falls back to "embedded mode" which:
- Creates a new ephemeral session (doesn't use the existing agent context)
- May use a different (smaller) model
- Times out after 30 seconds

With the gateway running:
- The CLI connects to the existing agent session via WebSocket
- Uses the configured model (e.g., `huihui_ai/qwen3.5-abliterated:27b`)
- Preserves conversation context and agent personality

### 6.2 Gateway Startup (automatic)

The fleet_agent.py code above automatically starts the gateway if it's not already running. It:
1. Checks `http://127.0.0.1:18789/health`
2. If unreachable, runs `openclaw gateway --port 18789` in background
3. Polls health endpoint until ready (up to 10 seconds)

### 6.3 Manual Gateway Start (for testing)

```bash
openclaw gateway --port 18789 --allow-unconfigured
```

Verify it's running:
```bash
curl -s http://127.0.0.1:18789/health
# Expected: {"ok":true,"status":"live"}
```

---

## 7. Register and Test

### 7.1 Start the Fleet Agent

```bash
cd /home/REDACTED/.openclaw/workspace
nohup python3 fleet_agent.py > /tmp/fleet_agent.log 2>&1 &
```

### 7.2 Verify Registration

```bash
# Check the router knows the agent
curl -s http://127.0.0.1:8080/agents
# Expected: [{"name":"REDACTED","endpoint":"http://0.0.0.0:9001","status":"online",...}]
```

Notice the endpoint was rewritten from `127.0.0.1:9001` to `0.0.0.0:9001` — this is the Docker bridge IP so the router container can reach the host.

### 7.3 Test via Dispatch API

```bash
# Send a test message directly to the agent
curl -s -X POST http://127.0.0.1:8080/dispatch \
  -H "Content-Type: application/json" \
  -d '{"agent_name":"REDACTED","message":"hello","respond_to":"test"}'
# Expected: {"agent":"REDACTED","status":"dispatched"}
```

### 7.4 Test via Mattermost

Send a message in the admin↔REDACTED DM channel. Watch:

```bash
# Monitor router logs
docker logs agentfleet-router-1 --tail 5 --follow

# Monitor GPU power spike (LLM is processing)
watch -n 1 nvidia-smi --query-gpu=power.draw --format=csv,noheader
```

The response will take 30-60 seconds (normal for a 27B model).

---

## 8. Production Hardening

### 8.1 Systemd Service for Fleet Agent

Create `/etc/systemd/system/fleet-agent.service`:

```ini
[Unit]
Description=Fleet Agent for OpenClaw
After=network.target
Wants=network.target

[Service]
Type=simple
User=REDACTED
WorkingDirectory=/home/REDACTED/.openclaw/workspace
ExecStart=/usr/bin/python3 /home/REDACTED/.openclaw/workspace/fleet_agent.py
Restart=always
RestartSec=5
StartLimitIntervalSec=60
StartLimitBurst=3
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
```

Enable:
```bash
sudo systemctl daemon-reload
sudo systemctl enable fleet-agent
sudo systemctl start fleet-agent
```

### 8.2 Keep OpenClaw Gateway Alive

The fleet_agent auto-starts the gateway on demand. But for zero latency, keep it running permanently:

**Option A: Systemd user service**

Create `~/.config/systemd/user/openclaw-gateway.service`:

```ini
[Unit]
Description=OpenClaw Gateway
After=network.target ollama.service

[Service]
Type=simple
ExecStart=/usr/bin/openclaw gateway --port 18789
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
```

Enable:
```bash
systemctl --user daemon-reload
systemctl --user enable openclaw-gateway
systemctl --user start openclaw-gateway
```

**Option B: nohup from fleet_agent startup**

The fleet_agent already auto-starts the gateway. This is sufficient for most cases.

### 8.3 Firewall

The router needs these ports:
- `8080` - Router API (agent registration, dispatch, health)
- `9090` - Router metrics (optional)
- `8065` - Mattermost web UI (optional)

The fleet agent needs:
- `9001` - Message endpoint (localhost only)

The gateway needs:
- `18789` - Gateway WebSocket (localhost only)

None of these should be exposed to the internet. The router is on the Docker bridge network.

---

## 9. Troubleshooting

### Symptom: Agent registers but router can't reach it

**Error:** `dial tcp 127.0.0.1:9001: connect: connection refused`

**Fix:** The agent registered with `127.0.0.1`. The router runs in Docker — `127.0.0.1` inside the container is the container's own loopback. The router's `HOST_GATEWAY` setting must rewrite it:

1. Verify the router has `HOST_GATEWAY=0.0.0.0` set
2. Check the agent's endpoint after registration:
   ```bash
   curl -s http://127.0.0.1:8080/agents
   # Should show 0.0.0.0:9001, not 127.0.0.1:9001
   ```

### Symptom: Agent responds with generic greetings instead of agent personality

**Error:** Responses are "What's on your mind?" or "Hello! How can I help?" — fast (3-10s), no GPU spike

**Root cause:** The OpenClaw gateway is not running. The `openclaw agent` CLI falls back to embedded mode, creating a new session with a tiny default model instead of connecting to the existing agent session.

**Fix:**
1. Verify gateway is running: `curl -s http://127.0.0.1:18789/health`
2. If unreachable, gateway startup failed or was killed
3. Check the gateway startup logic in fleet_agent.py:
   ```bash
   cat /tmp/fleet_agent.log | grep GATEWAY
   ```
4. Manual test: start gateway, then send message:
   ```bash
   openclaw gateway --port 18789 &
   sleep 3
   openclaw agent --session-id main --message "test" --timeout 60
   ```

### Symptom: Infinite message cascade in DM channel

**Error:** Channel floods with "thinking" ↔ "busy" ↔ "response" messages

**Root cause:** The router's self-message filter was not configured or broken. When the router posts a message to the channel, the gateway WebSocket receives it and re-dispatches it if the filter doesn't catch it.

**Fix:** The gateway must filter out bot-generated messages by content pattern:
```go
isBot := strings.HasPrefix(post.Message, ":robot_face:") ||
    strings.HasPrefix(post.Message, ":warning:") ||
    strings.HasPrefix(post.Message, "**")
```

This is in `gateway.go` `handlePosted()`. If you see cascade, the filter is not deployed.

### Symptom: Agent endpoint stops responding after heavy load

**Error:** `connection reset by peer` or `i/o timeout` on port 9001

**Root cause:** The fleet_agent's background threads from `trigger_openclaw_processing()` caused thread exhaustion. Each dispatch spawned a daemon thread, and Python has no built-in thread limit.

**Fix:** Ensure the fleet_agent.py uses synchronous processing (no background threads for inbox writes). The reference fleet_agent.py above does NOT use threads — it processes synchronously.

### Symptom: `openclaw agent` returns "Invalid session ID"

**Error:** `Invalid session ID: agent:main:explicit:main`

**Fix:** The session ID is the internal `sessionId` field from sessions.json, NOT the key. Check:
```bash
python3 -c "
import json
s = json.load(open('/home/REDACTED/.openclaw/agents/main/sessions/sessions.json'))
for key, val in s.items():
    print(f'sessionId for {key}: {val.get(\"sessionId\",\"?\")}')
"
```

Use the `sessionId` value (usually `"main"`), not the full key path.

---

## Appendix: File Reference

| File | Path | Purpose |
|------|------|---------|
| Router Go code | `/home/REDACTED/projects/agentsmesh/router/main.go` | HTTP API + worker pool |
| Gateway Go code | `/home/REDACTED/projects/agentsmesh/router/gateway.go` | WebSocket listener + DM detection |
| Dockerfile | `/home/REDACTED/projects/agentsmesh/router/Dockerfile` | Router container build |
| Docker Compose | `/opt/agentfleet/docker-compose.yml` | Stack deployment |
| Reference fleet_agent | `/home/REDACTED/.openclaw/workspace/fleet_agent.py` | Agent bridge script |
| OpenClaw sessions | `/home/REDACTED/metamorphosis-agent/.openclaw/agents/main/sessions/sessions.json` | Session ID database |
| Router logs | `docker logs agentfleet-router-1` | All routing activity |
| fleet_agent logs | `/tmp/fleet_agent.log` | Agent-side debug output |
| Gateway logs | `/tmp/openclaw/openclaw-*.log` | Gateway startup and errors |
