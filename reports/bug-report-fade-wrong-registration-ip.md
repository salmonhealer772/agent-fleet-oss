# BUG REPORT: REDACTED fleet_agent registers with wrong IP for cross-machine dispatch

**Date:** 2026-06-26  
**Time:** 10:11 PDT  
**File:** `reports/bug-report-REDACTED-wrong-registration-ip.md`

---

## Symptom

User sends message to REDACTED DM in Mattermost. Router dispatches to `0.0.0.0:9002` and gets `connection refused`. Error message in the DM:

```
:warning: REDACTED did not respond (error: Post "http://0.0.0.0:9002/message": dial tcp 0.0.0.0:9002: connect: connection refused)
```

## Evidence

### Evidence A — fleet_agent.py registers with `127.0.0.1`

File: `/home/REDACTED/fade_agent.py`, line 118

```python
"endpoint": f"http://127.0.0.1:{AGENT_PORT}"
```

The agent tells the router "I'm at 127.0.0.1:9002."

**How to verify:**
```bash
grep "127.0.0.1" /home/REDACTED/fade_agent.py | grep endpoint
```

### Evidence B — Router rewrites `127.0.0.1` to `HOST_GATEWAY` (`0.0.0.0`)

File: `/home/REDACTED/projects/agentsmesh/router/main.go`, lines 535-543

```go
// Rewrite loopback endpoints for Docker bridge accessibility
if api.config.HostGateway != "" {
    if strings.Contains(reg.Endpoint, "127.0.0.1") {
        reg.Endpoint = strings.Replace(reg.Endpoint, "127.0.0.1", api.config.HostGateway, 1)
    }
```

The router's `HOST_GATEWAY` env var is set to `0.0.0.0` (the Docker bridge IP on REDACTED). So when the agent registers with `127.0.0.1:9002`, the router stores it as `0.0.0.0:9002`.

**How to verify:**
```bash
# On REDACTED, check the running router's config
docker inspect agentfleet-router-1 --format '{{range .Config.Env}}{{println .}}{{end}}' | grep HOST_GATEWAY
```

### Evidence C — The router dispatches to `0.0.0.0:9002` (REDACTED's IP, NOT REDACTED)

The error message itself proves this:

```
Post "http://0.0.0.0:9002/message": dial tcp 0.0.0.0:9002: connect: connection refused
```

`0.0.0.0` is the Docker bridge gateway IP **on REDACTED**. The router runs inside a Docker container on REDACTED. When it tries to reach `0.0.0.0:9002`, it's hitting REDACTED's bridge interface. Nothing is listening there — the REDACTED agent is on **REDACTED** at Tailscale IP `0.0.0.0`.

**How to verify (on REDACTED):**
```bash
# 0.0.0.0 is the Docker bridge gateway
ip addr show br-c3915606fce2 | grep inet
# Expected: inet 0.0.0.0/16

# Nothing is listening on port 9002 on REDACTED
ss -tlnp | grep 9002
# Expected: (no output — connection refused)
```

### Evidence D — The reference doc only works for same-machine agents

File: `/home/REDACTED/.openclaw/workspace/plans/hook-up-agent-to-dashboard.md`, section 5.1 (reference fleet_agent.py), line 408:

```python
"endpoint": f"http://127.0.0.1:{AGENT_PORT}"
```

And section 3.2, line 185:

```
HOST_GATEWAY | 0.0.0.0 | Docker bridge IP → rewrites agent 127.0.0.1 endpoints
```

The doc assumes the agent runs on the **same machine as the router** (REDACTED). When `127.0.0.1` is rewritten to `0.0.0.0`, it correctly reaches the host machine. But for **cross-machine agents**, `0.0.0.0` is the wrong IP.

---

## Root Cause

The fleet_agent.py's registration endpoint is hardcoded to `127.0.0.1`. The router's `HOST_GATEWAY` rewrite assumes the agent is on the same machine. For cross-machine agents, the registration must use the agent's **routable Tailscale IP** (`0.0.0.0`), not `127.0.0.1`.

## Resolution

The registration endpoint in fleet_agent.py needs to use a routable IP when the agent is on a different machine from the router. Options:

1. **Replace `127.0.0.1` with the machine's Tailscale IP** in the registration payload
2. **Add a `ROUTABLE_HOST` env var** that overrides the registration IP
3. **Detect the machine's IP automatically** at startup
