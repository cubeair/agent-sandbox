#!/usr/bin/env python3
"""Scripted Messages-compatible model endpoint for the agent benchmark.

The DeepSeek Harness speaks the Anthropic Messages protocol to
``$DEEPSEEK_BASE_URL/v1/messages``. This server implements just enough of that
protocol to drive a real harness session without a provider key: each request
consumes the next step of a JSON script and streams either tool calls or a final
text answer.

The harness is real (agent loop, tools, session log); only the model is
scripted. Point ``DEEPSEEK_BASE_URL`` at ``http://127.0.0.1:<port>/v1`` and set
``DEEPSEEK_API_KEY`` to any non-empty placeholder.
"""

from __future__ import annotations

import argparse
import json
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

SCRIPT: list[dict] = []
LOCK = threading.Lock()
STEP = 0
RECORDS: list[dict] = []
LOG_PATH: Path | None = None


def take_step() -> dict:
    """Return the next scripted step, or a terminal message when exhausted."""
    global STEP
    with LOCK:
        index = STEP
        STEP += 1
        if LOG_PATH is not None:
            LOG_PATH.write_text(json.dumps({"step": index, "records": RECORDS}, indent=2) + "\n")
    if index >= len(SCRIPT):
        return {"text": "script exhausted"}
    return SCRIPT[index]


def sse(payload: dict) -> bytes:
    """Encode one SSE event the way the reference mock server does."""
    return f"event: {payload['type']}\ndata: {json.dumps(payload)}\n\n".encode()


def message_start() -> list[bytes]:
    """Open one assistant message."""
    return [
        sse(
            {
                "type": "message_start",
                "message": {
                    "id": "mock-message",
                    "type": "message",
                    "role": "assistant",
                    "model": "mock-model",
                    "content": [],
                    "usage": {"input_tokens": 12, "output_tokens": 0},
                },
            }
        )
    ]


def text_events(text: str) -> list[bytes]:
    """Stream a text answer."""
    events = [sse({"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}})]
    for start in range(0, len(text), 200):
        chunk = text[start : start + 200]
        events.append(sse({"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": chunk}}))
    events.append(sse({"type": "content_block_stop", "index": 0}))
    events.append(
        sse(
            {
                "type": "message_delta",
                "delta": {"stop_reason": "end_turn", "stop_sequence": None},
                "usage": {"output_tokens": len(text)},
            }
        )
    )
    return events


def tool_events(step: dict) -> list[bytes]:
    """Stream one or more tool calls."""
    calls = step.get("calls")
    if calls is None:
        calls = [{"name": step.get("tool", "bash"), "input": step.get("input", {})}]
    events: list[bytes] = []
    for index, call in enumerate(calls):
        call_id = f"mock-call-{STEP}-{index}"
        events.append(
            sse(
                {
                    "type": "content_block_start",
                    "index": index,
                    "content_block": {"type": "tool_use", "id": call_id, "name": call["name"], "input": {}},
                }
            )
        )
        payload = json.dumps(call.get("input", {}))
        midpoint = max(1, len(payload) // 2)
        for part in (payload[:midpoint], payload[midpoint:]):
            events.append(
                sse(
                    {
                        "type": "content_block_delta",
                        "index": index,
                        "delta": {"type": "input_json_delta", "partial_json": part},
                    }
                )
            )
        events.append(sse({"type": "content_block_stop", "index": index}))
    events.append(
        sse(
            {
                "type": "message_delta",
                "delta": {"stop_reason": "tool_use", "stop_sequence": None},
                "usage": {"output_tokens": 16 * len(calls)},
            }
        )
    )
    return events


class Handler(BaseHTTPRequestHandler):
    """Serve the Messages endpoint and a model listing."""

    protocol_version = "HTTP/1.1"

    def log_message(self, fmt: str, *args) -> None:  # noqa: D102 - quiet server
        sys.stderr.write("mock-llm: " + fmt % args + "\n")

    def do_GET(self) -> None:  # noqa: N802 - http.server API
        if self.path.rstrip("/").endswith("/models"):
            body = json.dumps(
                {
                    "object": "list",
                    "data": [
                        {
                            "id": "deepseek-v4-flash",
                            "object": "model",
                            "owned_by": "mock",
                            "context_window": 1048576,
                        }
                    ],
                }
            ).encode()
            self.send_response(200)
            self.send_header("content-type", "application/json")
            self.send_header("content-length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        self.send_error(404)

    def do_POST(self) -> None:  # noqa: N802 - http.server API
        length = int(self.headers.get("content-length", "0"))
        raw = self.rfile.read(length) if length else b"{}"
        try:
            request = json.loads(raw)
        except json.JSONDecodeError:
            request = {"raw": raw.decode("utf-8", "replace")}
        with LOCK:
            RECORDS.append(
                {
                    "path": self.path,
                    "model": request.get("model"),
                    "messages": len(request.get("messages", [])),
                    "tools": [
                        tool.get("name") for tool in request.get("tools", []) if isinstance(tool, dict)
                    ],
                    "last_role": (request.get("messages") or [{}])[-1].get("role"),
                }
            )
        # A request with no tools is an auxiliary call (session title, summary).
        # It must not consume a scripted tool step.
        step = take_step() if request.get("tools") else {"text": "Benchmark session"}
        self.send_response(200)
        self.send_header("content-type", "text/event-stream; charset=utf-8")
        self.send_header("cache-control", "no-cache")
        self.send_header("connection", "keep-alive")
        self.end_headers()
        events = message_start()
        if "calls" in step or "tool" in step:
            events += tool_events(step)
        else:
            events += text_events(step.get("text", ""))
        events.append(sse({"type": "message_stop"}))
        for event in events:
            self.wfile.write(event)
            self.wfile.flush()


def main() -> None:
    """Load the script and serve until interrupted."""
    global SCRIPT, LOG_PATH
    parser = argparse.ArgumentParser()
    parser.add_argument("--port", type=int, default=18081)
    parser.add_argument("--script", required=True)
    parser.add_argument("--log", default="")
    args = parser.parse_args()
    SCRIPT = json.loads(Path(args.script).read_text())["steps"]
    if args.log:
        LOG_PATH = Path(args.log)
        LOG_PATH.parent.mkdir(parents=True, exist_ok=True)
        LOG_PATH.write_text(json.dumps({"steps": len(SCRIPT), "records": []}, indent=2) + "\n")
    server = ThreadingHTTPServer(("127.0.0.1", args.port), Handler)
    sys.stderr.write(f"mock-llm: listening on 127.0.0.1:{args.port} with {len(SCRIPT)} steps\n")
    sys.stderr.flush()
    server.serve_forever()


if __name__ == "__main__":
    main()
