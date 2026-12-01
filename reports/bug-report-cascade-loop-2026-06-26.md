# BUG REPORT: Infinite Cascade Loop — Router floods DM channel on any user message

**Date:** 2026-06-26  
**Time:** ~13:30 UTC onward (cascade still running at 13:36 UTC)  
**Reporter:** Fade  
**File:** `reports/bug-report-cascade-loop-2026-06-26.md`

---

## 1. The User's Message

The user sent "hi" into the admin↔REDACTED DM channel at approximately **13:30 UTC (6:30 PDT)**.

### How to verify — SSH into REDACTED and run:

```bash
ssh who@0.0.0.0

TOKEN=$(curl -s -X POST http://127.0.0.1:8065/api/v4/users/login \
  -H "Content-Type: application/json" \
  -d '{"login_id":"redacted@example.com","password":"REDACTED"}' \
  -D - 2>&1 | grep "^Token:" | tr -d "\r" | awk '{print $2}')

# Fetch all posts in the admin-REDACTED DM channel
curl -s -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:8065/api/v4/channels/REDACTED/posts?per_page=200" \
  2>/dev/null | python3 -c '
import json,sys
d = json.load(sys.stdin)
for pid in d.get("order", []):
    p = d["posts"][pid]
    m = p["message"]
    # Filter out bot-generated messages
    if not any(kw in m for kw in [":robot_face:", ":warning:", "**REDACTED:**"]):
        print("HUMAN MESSAGE FOUND: ts=%s user=%s msg=%s" % (p["create_at"], p["user_id"][:12], repr(m)))
'

```

**Expected result:** At least one human-authored message (the "hi") will be found, with `user_id` matching the admin user.

**Actual at 13:36 UTC:** 100+ posts in the channel, ALL bot-generated. The user's "hi" was pushed past the `per_page=100` window. Pagination with `page=2` or higher would reveal it.

**Evidence file:** `/tmp/mm_raw.json` on REDACTED (created by the investigation commands)

---

## 2. Full Message Path Trace

### Step 1: User sends "hi" → Mattermost stores it

**Evidence file:** PostgreSQL `posts` table inside the `mattermost` database, channel ID `REDACTED`.

**How to verify:**
```bash
# Check the database directly
docker exec agentfleet-postgres-1 psql -U mmuser -d mattermost -c \
  "SELECT create_at, userid, message FROM posts WHERE channelid='REDACTED' ORDER BY create_at DESC LIMIT 5;"
```

### Step 2: Mattermost pushes "posted" event over WebSocket

**Evidence file:** Router log (docker)
```bash
ssh who@0.0.0.0 "docker logs agentfleet-router-1 2>&1 | grep -E 'INCOMING|@mention|DM detected|dispatch'"
```

**Expected log lines:** (at time of the user's message)
```
[gateway] INCOMING: user=7t6py... msg="hi"
[gateway] DM detected: routing ... -> REDACTED (msg="hi")
```

### Step 3: Gateway posts "thinking" indicator to channel

**Code path:**
```
File: /home/REDACTED/projects/agentsmesh/router/gateway.go
Function: handlePosted() → lines 395-410
Line 403: g.mm.PostMessage(post.ChannelID, ":robot_face: **REDACTED** is thinking...")
```

**Evidence:** The `:robot_face: **REDACTED** is thinking...` post appears in the channel DB immediately after the user's message timestamp.

### Step 4: This "thinking" post triggers a NEW "posted" event

**Evidence:** Repeated pattern in the DB shows "thinking" → "busy" → "thinking" → "busy" → ... with NO user messages in between.

### Step 5: ◆ THE BUG — filter fails, dispatches the "thinking" post to the agent

**Code path:**
```
File: /home/REDACTED/projects/agentsmesh/router/gateway.go
Function: handlePosted() → lines 387-391

    // Ignore messages from the bot itself
    if post.UserID == g.userID {
        log.Printf("[gateway] SKIP: own message (user=%s)", g.userID[:12])
        return
    }
```

**What should happen:** `post.UserID` = `"REDACTED"` (the admin/bot user). `g.userID` should also be `"REDACTED"`. The comparison should match → skip the event.

**What actually happens:** The comparison evaluates to `false` — the post is NOT skipped. The event passes through to DM detection, which matches REDACTED, and dispatches to the agent.

**Probable cause:** `g.userID` is empty (`""`). The `login()` function in gateway.go (lines 175-190) attempts to parse the user ID from the Mattermost login response body:
```
File: /home/REDACTED/projects/agentsmesh/router/gateway.go → lines 185-189

    var userResp struct {
        ID string `json:"id"`
    }
    json.NewDecoder(resp.Body).Decode(&userResp)
    g.userID = userResp.ID
```

If `resp.Body` has already been consumed (e.g., by a prior read in the same function), `json.Decode` gets an empty stream, and `g.userID` remains `""`. With `g.userID = ""`, the comparison `post.UserID == ""` is false for every real post, so **nothing is ever filtered**.

### Step 6 → ∞: The cascade

Once the filter breaks:
1. Every "thinking" post triggers a dispatch → "busy" error → posted to channel
2. That "busy" post triggers another dispatch → another "busy" → repeat
3. The queue fills → `ErrQueueFull` → router posts "REDACTED is busy"
4. That ALSO triggers a dispatch → repeat
5. Within ~1 second, 50+ messages flood the channel
6. The agent at port 9001 gets overwhelmed → i/o timeouts
7. Cascade accelerates — 100+ messages in ~3 minutes

**Evidence — DB pattern at 13:36 UTC:**
```
ALL 100 posts (newest first):
  ts=1782480972291  :robot_face: REDACTED is thinking...
  ts=1782480972270  :warning: REDACTED is busy right now
  ts=1782480972157  :robot_face: REDACTED is thinking...
  ts=1782480972133  :warning: REDACTED is busy right now
  ...(alternating for 100 posts)...
  ts=1782480967063  **REDACTED:** {"reply": "Received from ...: ...thinking..."}
  ts=1782480967029  :robot_face: REDACTED is thinking...
  ts=1782480967011  :warning: REDACTED is busy right now
  ...(more alternating)...
  ts=1782480966456  **REDACTED:** {"reply": "Received from ...: ...thinking..."}
```

**Evidence — router health:**
```bash
curl -s http://127.0.0.1:8080/health
```
Returns `{"agents_online":2, "agents_registered":2, "queue_depth":0, ...}` — cascade is consuming everything but queue is keeping up.

### Step 7: Agent endpoint dies

```bash
timeout 3 curl -s http://127.0.0.1:9001/message -X POST -H 'Content-Type: application/json' -d '{"message":"ping"}'
# Returns nothing (exit code 124) — connection timed out
```

The fleet_agent.py at port 9001 is overwhelmed by concurrent requests. The agent's background processing threads are all stuck on `ov.py` subprocess calls, and the main HTTP thread pool is exhausted.

**Evidence — inbox files showing the flood:**
```bash
ls -lt /home/REDACTED/.openclaw/workspace/.openclaw/inbox/*.json | head -3
```
```
msg_20260626_133625_Thread-20288 (bg).json  ← thread 20288!
msg_20260626_133625_Thread-20287 (bg).json
msg_20260626_133625_Thread-20286 (bg).json
```

20,000+ background threads have been spawned trying to process the cascade.

---

## 3. Root Cause Summary

| # | Issue | Location | Evidence |
|---|-------|----------|----------|
| 1 | `g.userID` is empty | `/home/REDACTED/projects/agentsmesh/router/gateway.go` line 188 | 100% of bot posts pass the filter — proof that `post.UserID == g.userID` is never true |
| 2 | No rate limiting | `gateway.go` handlePosted() | Every posted event triggers an immediate dispatch, even from the router's own messages |
| 3 | No circuit breaker | (missing entirely) | Once cascade starts, nothing stops it — no max-per-second, no loop detection, no cooldown |
| 4 | Agent has no concurrency limit | `/home/REDACTED/.openclaw/workspace/fleet_agent.py` handle_message() | Spawns 20k+ background threads because every dispatch triggers `trigger_openclaw_processing()` |
| 5 | Response is re-dispatched | `gateway.go` DM detection | The `**REDACTED:** {"reply":...}` response message matches DM detection → gets routed back to agent |

---

## 4. How to Reproduce

1. SSH to REDACTED: `ssh -i ~/.ssh/id_fabean who@0.0.0.0`
2. Wait for the cascade to calm down (or kill the router and restart)
3. Send ANY message in the admin↔REDACTED DM channel
4. Watch the channel flood with "thinking" ↔ "busy" messages

**Expected:** One thinking indicator, one agent response, done.
**Actual:** ~100 messages/second cascade until manually stopped.

---

## 5. Relevant Source Files

| File | Path | Role |
|------|------|------|
| Router gateway | `/home/REDACTED/projects/agentsmesh/router/gateway.go` | WebSocket handler, DM detection, message dispatch |
| Router main | `/home/REDACTED/projects/agentsmesh/router/main.go` | HTTP API, worker pool, registration |
| Router Dockerfile | `/home/REDACTED/projects/agentsmesh/router/Dockerfile` | Container build |
| Docker compose | `/opt/agentfleet/docker-compose.yml` | Service definitions on REDACTED |
| fleet_agent.py | `/home/REDACTED/.openclaw/workspace/fleet_agent.py` | Agent HTTP endpoint on port 9001 |
| Inbox files | `/home/REDACTED/.openclaw/workspace/.openclaw/inbox/` | Message queue for OpenClaw processing |
| Mattermost DB | PostgreSQL on REDACTED, `mattermost` database | All chat message storage |
| Bug report | `/home/REDACTED/.openclaw/workspace/reports/bug-report-cascade-loop-2026-06-26.md` | This file |

---

## 6. Verification Commands for Reviewer

All commands assume SSH access to REDACTED as `who` or `appjedi`.

```bash
# 1. Check the DM channel is flooded
TOKEN=$(curl -s -X POST http://127.0.0.1:8065/api/v4/users/login \
  -H "Content-Type: application/json" \
  -d '{"login_id":"redacted@example.com","password":"REDACTED"}' \
  -D - 2>&1 | grep "^Token:" | tr -d "\r" | awk '{print $2}')
curl -s -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:8065/api/v4/channels/REDACTED/posts" \
  2>/dev/null | python3 -c 'import json,sys; d=json.load(sys.stdin); print("Total posts:", len(d.get("order",[])))'

# 2. Check the gateway self-filter
# Read gateway.go lines 385-395
cat /home/REDACTED/projects/agentsmesh/router/gateway.go | sed -n '385,395p'

# 3. Check router health
curl -s http://127.0.0.1:8080/health

# 4. Check agent inbox for thread explosion
ls /home/REDACTED/.openclaw/workspace/.openclaw/inbox/*.json | wc -l
```
