# BUG REPORT: Plugin installation logs pollute agent response in embedded mode

**Date:** 2026-06-26  
**File:** `/home/REDACTED/.openclaw/workspace/reports/bug-report-plugin-logs-in-response.md`

---

## Symptom

Messages sent to the REDACTED DM return responses that contain plugin installation progress lines (`[plugins] ...`) prepended to the actual agent reply.

## Evidence

### Evidence A — Polluted response in Mattermost DM channel

Channel `REDACTED` (admin↔REDACTED DM) at 10:44 PDT:

```
REDACTED: {"reply": "[plugins] amazon-bedrock staging bundled runtime deps...
[plugins] amazon-bedrock-mantle installed bundled runtime deps in 26867ms...
[plugins] anthropic-vertex staging bundled runtime deps...
<ACTUAL RESPONSE BURIED HERE>", "status": "processed"}
```

**Verification:** `GET /api/v4/channels/REDACTED/posts` — look for `**REDACTED:**` posts, the `reply` field contains `[plugins]` lines.

### Evidence B — Response parser takes entire stdout without filtering

File: `/home/REDACTED/fade_agent.py`, lines 81-89 (before fix):

```python
reply = "(no response)"
stdout = result.stdout or ""
if "Session terminated" in stdout:
    reply = stdout.split("Session terminated")[-1]
elif stdout.strip():
    reply = stdout.strip()  # ← grabs ALL stdout, including plugin logs
```

**Verification:** `sed -n '81,89p' /home/REDACTED/fade_agent.py` shows the original parser.

### Evidence C — CLI falls to embedded mode due to gateway auth failure

The `openclaw agent --session-id ...` CLI tries to connect to `ws://127.0.0.1:18789`. The gateway requires auth token. The CLI connects with `gateway.remote.token` which was empty. Auth fails → embedded fallback.

Gateway log at `/tmp/openclaw-1003/openclaw-2026-06-26.log` (10:23-10:27 PDT):

```json
{"message":"gateway connect failed: GatewayClientRequestError: unauthorized: gateway token mismatch..."}
{"message":"EMBEDDED FALLBACK: Gateway agent failed; running embedded agent..."}
```

**Verification:**
```bash
grep -c "token mismatch\|EMBEDDED FALLBACK" /tmp/openclaw-1003/openclaw-2026-06-26.log
```
If this returns > 0, the gateway auth is still failing. If 0, the gateway was restarted with the fix.

### Evidence D — Embedded mode installs plugins on first run

The embedded runtime installs plugin dependencies the first time it runs. These writes to stdout:

```
[plugins] amazon-bedrock staging bundled runtime deps...
[plugins] web-readability installed bundled runtime deps in 4880ms...
```

The `reply = stdout.strip()` grabs everything, including these lines.

**Verification:** These lines don't appear in log files (they're stdout, not logs). They're visible in the Mattermost response itself (Evidence A).

### Evidence E — Config fix applied but embedded gateway hasn't picked it up

File: `/home/REDACTED/.openclaw/openclaw.json`, gateway section:

```json
"gateway": {
    "auth": { "mode": "token", "token": "REDACTED" },
    "remote": { "token": "REDACTED" }  ← set at 10:27 PDT
}
```

This fix was applied to the config FILE. But the embedded gateway on port 18789 was started by the OpenClaw session at session startup time, BEFORE the config was fixed. The gateway loaded the old config into memory and keeps running with it. The new config only takes effect when the gateway restarts.

Killing the gateway (`fuser -k 18789/tcp`) doesn't help — the session immediately re-spawns it from the IN-MEMORY config it loaded at startup, not from the file.

**Verification:**
```bash
python3 -c "
import json
c = json.load(open('/home/REDACTED/.openclaw/openclaw.json'))
match = c['gateway']['auth']['token'] == c['gateway'].get('remote',{}).get('token','')
print('Config file tokens match:', match)
# This checks the FILE. The RUNNING gateway has different config in memory.
print('Gateways currently running:')
import subprocess
r = subprocess.run(['ss', '-tlnp'], capture_output=True, text=True)
for line in r.stdout.split('\n'):
    if '18789' in line:
        print(' ', line.strip())
"
```

---

## Root Cause

The `openclaw agent --session-id ...` CLI fails to authenticate with the gateway (empty `remote.token` config at gateway startup time). The CLI falls back to embedded mode. Embedded mode installs plugins on first run, writing to stdout. The response parser takes all stdout including plugin logs.

## Patch Size

**2 lines of changes across 2 files:**

| File | Change | Lines | Status |
|------|--------|-------|--------|
| `/home/REDACTED/fade_agent.py` | Add `clean_lines` filter for `[plugins]` lines | +1 line | ✅ Applied |
| `/home/REDACTED/.openclaw/openclaw.json` | Set `remote.token` to match `auth.token` | +1 line | ✅ Applied |

The third fix (gateway restart) requires a full OpenClaw session restart, which cannot be done without ending this conversation.
