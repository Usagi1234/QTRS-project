# Discord Webhook Setup — QTRS Research Notifications

Use a Discord webhook for research notifications only (`RESEARCH SIGNAL`, hourly summaries, daily reports in Asia/Bangkok).

**Never** commit real webhook URLs into the repo, docs examples that get committed with secrets, or chat exports stored as project files.

Actual sending belongs in Phase 3 (OpenBot/Discord outbox + retry). This document is setup and secret-handling guidance.

## Create a webhook
1. Open the Discord server and target channel
2. Channel settings → Integrations
3. Create a webhook named to identify QTRS research egress
4. Copy the URL into environment variable `DISCORD_WEBHOOK_URL`
5. Limit the webhook to that channel

URL shape: `https://discord.com/api/webhooks/<id>/<token>`  
`<token>` is secret. Rotate by deleting and recreating if exposed in git, chat, screenshots, or **logs**.

## Payload rules (Phase 3+)
`POST` to `$DISCORD_WEBHOOK_URL` with `Content-Type: application/json`

- Use `RESEARCH SIGNAL` for non-validated signals — not BUY as an order instruction
- Daily summary at 00:05 Asia/Bangkok
- Deduplicate logically with outbox `event_key`
- Never include trading API keys or the webhook URL inside message content
- **Redact** secrets and do not paste full raw news bodies into Discord; send short sanitized summaries only
- Application logs must redact webhook URLs/tokens; if a token appears in logs, rotate immediately

## Example request
Replace the URL from the environment at runtime. Do not paste a real URL into this file.

```bash
curl -X POST "$DISCORD_WEBHOOK_URL" \
  -H "Content-Type: application/json" \
  -d '{"content":"RESEARCH SIGNAL\nBTCUSDT 15m\np_up=0.00 selected=false\nevent_key: example"}'
```

Example numbers are placeholders, not measured results.

## Failure checklist
| Symptom | Check |
|---|---|
| No channel message | Outbox not sent or worker not running |
| HTTP 401/404 | URL rotated/deleted; update env |
| HTTP 429 | Back off via outbox retry |

## Safety
- Keep `LIVE_TRADING_ENABLED=false` in research scope
- Webhook is not a live order channel
- Rotate secrets on suspected exposure (including log leakage)
