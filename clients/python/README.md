# yaaf Python client

A dependency-free client for the yaaf control plane API (Python 3.9+).

```bash
pip install --pre yaaf-ai      # or, from a yaaf checkout: pip install ./clients/python
```

```python
from yaaf_ai import YaafClient

client = YaafClient("http://127.0.0.1:8080", api_key="yaaf_...")

# Background run
run = client.create_run("agt_123", "Summarise yesterday's tickets", environment="prod")
print(client.wait_for_run(run["id"])["finalText"])

# Chat on a thread, streaming events
thread = client.create_thread("agt_123", end_user_id="user-42")
print(client.chat(thread["id"], "Hello!"))

# Mint a token for your browser app
token = client.mint_end_user_token("user-42", agent_ids=["agt_123"])["token"]
```

If your customers are companies, name the one each user belongs to:

```python
client.mint_end_user_token("user-42", agent_ids=["agt_123"], account_id="globex")
client.update_account("globex", name="Globex", limits={"runsPerDay": 500, "monthlyBudgetUsd": 50})
print(client.get_account("globex")["usage"])

client.delete_end_user("user-42", account_id="globex")
client.delete_account("globex")  # and everything of its users
```

See [customer accounts](../../docs-site/guides/customer-accounts.md).

Stop a run:

```python
run = client.cancel_run(run_id)
print(run["status"], run.get("finalText"))  # "cancelled", and what the agent had written
```

Webhooks:

```python
hook = client.create_webhook("https://example.com/yaaf", events=["run.completed", "approval.required"])
secret = hook["secret"]  # shown once; store it

# In your receiver:
from yaaf_ai import verify_webhook_signature
ok = verify_webhook_signature(raw_body, request.headers.get("X-Yaaf-Signature"), secret)
```

`verify_webhook_signature` returns `False` for a missing or malformed header and
for an empty secret.

Errors raise `YaafError` with `.status` and `.message`, from streams too.
Requests time out after `timeout` seconds (30). Streams wait up to
`stream_connect_timeout` (10) to connect and raise `TimeoutError` after
`stream_read_timeout` (300) seconds of silence; the server sends a heartbeat
every 15 seconds. The full API is in
[docs/openapi.yaml](../../docs/openapi.yaml) and events in
[docs/events.md](../../docs/events.md).

Run the tests with `python3 -m unittest discover -s tests` from this folder.
