"""Python client for the yaaf control plane API (standard library only).

    from yaaf_ai import YaafClient
    client = YaafClient("http://127.0.0.1:8080", api_key="yaaf_...")
    run = client.create_run("agt_123", "Summarise yesterday's tickets")
    run = client.wait_for_run(run["id"])
    print(run["finalText"])

See docs/openapi.yaml for the full API and docs/events.md for events.
"""

from .client import YaafClient, YaafError, verify_webhook_signature

__all__ = ["YaafClient", "YaafError", "verify_webhook_signature"]
__version__ = "0.1.0"
