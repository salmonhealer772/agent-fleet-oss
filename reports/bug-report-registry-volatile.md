# BUG REPORT: Agent registry lost on router restart

**Date:** 2026-06-26  
**File:** `reports/bug-report-registry-volatile.md`

---

## Summary

The Router Bot stores agent registrations **in memory only**. When the router container restarts (Docker restart, crash, update), all agent registrations are permanently lost. Agents must re-register to be reachable again.

## Impact

Any agent that was registered before the restart becomes unreachable. Messages dispatched to them return `"agent not found"` errors. The Mattermost DM channels still exist, but the router has no record of which agent is at which endpoint.

This happened during this session when the router was restarted, losing all three agents (REDACTED, REDACTED, c3).

## Root cause

File: `router/main.go`, lines 97-99:

```go
type Registry struct {
    mu     sync.RWMutex
    agents map[string]*RegisteredAgent  // in-memory only, no persistence
}
```

The `Registry` is a plain Go map with no backing store. There's no database write, no file persistence, no snapshot. Every registration is ephemeral.

The `HandleRegister` function (line 452) only adds to the in-memory map. The registration data is never written to disk.

## Mitigation

Each fleet_agent.py calls `POST /register` on startup. If all agents restart after the router comes back, they re-register automatically. But if agents were running before the router restarts (which is the common case), they stay unregistered until their next registration attempt.

The heartbeat loop (every 30 seconds) does NOT re-register — it only sends `POST /heartbeat` which updates `LastSeen` but doesn't re-add a missing agent.

## Fix needed

Two options:

1. **Persist registry to disk** — write registrations to a JSON file on every update, reload on startup.
2. **Re-register on heartbeat miss** — if the heartbeat response indicates the agent isn't registered, the agent should re-register.

Both are straightforward to implement.
