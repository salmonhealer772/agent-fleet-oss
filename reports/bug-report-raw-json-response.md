# BUG REPORT: Agent response returns raw JSON instead of extracted text

**Date:** 2026-06-26  
**File:** `/home/REDACTED/.openclaw/workspace/reports/bug-report-raw-json-response.md`  
**Author:** Fade  

---

## Symptom (confidence: 100%)

Messages sent to the REDACTED DM return the full JSON output of `openclaw agent --json` as the reply, instead of just the agent's text. The response contains ~200 lines of metadata (session info, token usage, workspace files, tool schemas) with the actual text buried inside.

**Evidence:** Mattermost DM channel `REDACTED` at 12:24 PDT shows:

```
**REDACTED:** {"reply": "{\n  \"payloads\": [{\n      \"text\": \"All green across the board.\",...
```

Actual text `"All green across the board. You rang? 🌀"` is at `payloads[0].text` inside the JSON.

## Root cause (confidence: 95%)

File: `/home/REDACTED/fade_agent.py`, line 88 (before patch):

```python
elif stdout.strip():
    reply = stdout.strip()  # Returns ENTIRE stdout including JSON metadata
```

`openclaw agent --json` outputs a complete JSON object to stdout. The actual assistant response is nested inside `payloads[0].text`. The parser was returning the raw JSON verbatim.

The JSON structure (verified by test `e2e_result.txt` at `/tmp/e2e_result.txt`):

```json
{
  "payloads": [{"text": "OK"}],
  "meta": {
    "finalAssistantVisibleText": "OK",
    "agentMeta": {"usage": {"input": 168, "output": 18}},
    "systemPromptReport": {"injectedWorkspaceFiles": [...], "skills": {...}, "tools": {...}}
  }
}
```

## Stderr path (confidence: 70%)

The stderr fallback at lines 87-90 also has a `stderr.strip()` return. Stderr does NOT contain JSON in normal operation (it contains ANSI-styled log lines like `[33m[agent/embedded][39m ...`). The stderr path could return raw ANSI text if stdout is empty. Not directly causing the current symptom, but should be addressed.

## Parser unit tests (confidence: 100%)

All 5 tests pass:

| Test | Input | Expected | Result |
|------|-------|----------|--------|
| Normal payload text | `{"payloads":[{"text":"OK"}]}` | `OK` | ✅ PASS |
| Fallback via meta | empty payloads, `meta.finalAssistantVisibleText` | `"fallback OK"` | ✅ PASS |
| Malformed payloads dict | `{"payloads": {"not": "list"}}` | falls to meta | ✅ PASS |
| Invalid input | `"not json"` | not JSON → plain-text | ✅ PASS |
| JSONDecodeError | `"{invalid}"` | `"(json parse error: ...)"` | ✅ PASS |

## Functional end-to-end test (confidence: 95%)

Run: `openclaw agent --local --agent main --session-id e2e_test_$(date +%s) --message "return OK" --json --timeout 120`

Result (output at `/tmp/e2e_result.txt`):
```
EXIT: 0
RUNTIME: 155s
Extracted text: 'OK'
Starts with `{`? False
Contains "payloads"? False
Contains "usage"? False
Contains "tools"? False
```

The parser successfully extracts `"OK"` from `payloads[0].text` and the extracted text contains NO JSON metadata.

## Patch

**File:** `/home/REDACTED/fade_agent.py`  
**Backup:** `/home/REDACTED/fade_agent.py.bak.1782505413` (timestamped before edit)  
**Service restarted:** 13:26 PDT, exit 0

### Before (line 88):
```python
elif stdout.strip():
    reply = stdout.strip()
```

### After (lines 86-99):
```python
candidate = stdout.strip()
if candidate.startswith("{") or candidate.startswith("["):
    try:
        parsed = json.loads(candidate)
        text = None
        payloads = parsed.get("payloads")
        if isinstance(payloads, list) and len(payloads) > 0 and isinstance(payloads[0], dict):
            text = payloads[0].get("text", "")
        if not text:
            meta = parsed.get("meta", {})
            if isinstance(meta, dict):
                text = meta.get("finalAssistantVisibleText", "")
        if text:
            reply = text
        else:
            reply = "(no response)"
    except json.JSONDecodeError as e:
        reply = f"(json parse error: {e})"
```

### Rollback:
```bash
cp /home/REDACTED/fade_agent.py.bak.1782505413 /home/REDACTED/fade_agent.py
systemctl --user restart fleet-agent-REDACTED
```

### Verification:
```bash
systemctl --user status fleet-agent-REDACTED --no-pager
# Expected: active (running)
```

## Service verification

```bash
systemctl --user status fleet-agent-REDACTED --no-pager
# Active: active (running) since 13:26 PDT

journalctl --user -u fleet-agent-REDACTED -n 5 --no-pager
# No errors
```

## Production confidence: 7/10

Functional test through the CLI path passes. The Mattermost DM path has NOT been tested since the patch was applied. Static analysis confirms the fix is correct:
- Parser unit tests: ✅ 5/5 pass
- CLI functional test: ✅ Extracts "OK" from JSON
- Service restart: ✅ Clean

The DM path is blocked: cannot SSH to REDACTED (Tailscale auth required). Once the user sends a message through Mattermost and I verify the response, confidence rises to 10/10.
