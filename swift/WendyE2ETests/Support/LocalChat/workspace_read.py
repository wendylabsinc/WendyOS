"""Join a real workspace read to both provider exchanges and the original CLI events."""
import gzip
import http.client
import io
import json
from pathlib import Path
import runpy
import sys


class CapturedResponses(io.BytesIO):
    """Feed consecutive HTTP responses on one captured keep-alive connection to HTTPResponse."""

    def makefile(self, mode):
        return self

    def close(self):
        # HTTPResponse closes its file at the end of each response; keep our byte cursor.
        pass


def exchanges(streams):
    for requests, responses, _ in streams:
        req = io.BytesIO(requests)
        res = CapturedResponses(responses)
        while line := req.readline():
            assert line == b"POST /v1/chat/completions HTTP/1.1\r\n"
            headers = http.client.parse_headers(req)
            assert not headers.get("Authorization") and not headers.get("Transfer-Encoding")
            size = int(headers["Content-Length"])
            assert 0 < size <= 4 << 20
            body = req.read(size)
            assert len(body) == size
            response = http.client.HTTPResponse(res)
            response.begin()
            assert response.status == 200 and response.headers.get_content_type() == "text/event-stream"
            data = response.read()
            if response.headers.get("Content-Encoding") == "gzip":
                data = gzip.decompress(data)
            yield json.loads(body), data
        assert not res.read(1)


def reply(body):
    frames = [line[5:].strip() for line in body.splitlines() if line.startswith(b"data:")]
    assert frames.pop() == b"[DONE]"
    text, finishes, calls = [], [], []
    for frame in frames:
        event = json.loads(frame)
        assert not event.get("error") and event["model"] == "qwen2.5:0.5b"
        for choice in event["choices"]:
            assert choice["index"] == 0 and not finishes
            delta = choice["delta"]
            text.append(delta.get("content") or "")
            calls.extend(delta.get("tool_calls") or [])
            if choice.get("finish_reason"):
                finishes.append(choice["finish_reason"])
    finish, = finishes
    return "".join(text), finish, calls


def verify(streams, events, prompt, value):
    (initial, first), (follow, last) = exchanges(streams)
    assert initial["model"] == "qwen2.5:0.5b" and initial["stream"] is True
    assert "tool_choice" not in initial and initial["max_tokens"] == 256
    assert any(t["function"]["name"] == "workspace_read" for t in initial["tools"])
    assert value not in json.dumps(initial).lower() and value not in first.decode().lower()
    system, user = initial["messages"]
    assert system["role"] == "system" and "Startup skill (profiles/developer/SKILL.md)" in system["content"]
    assert user == {"role": "user", "content": prompt}
    initial_text, finish, calls = reply(first)
    assert finish in ("tool_calls", "stop") and calls
    assert all(c.get("index", 0) == 0 for c in calls)
    name = "".join(c.get("function", {}).get("name", "") for c in calls)
    arguments = json.loads("".join(c.get("function", {}).get("arguments", "") for c in calls))
    # Wendy assigns this ID to the first structured call if the compatible server omits it.
    call_id = "".join(c.get("id", "") for c in calls) or "wendy_call_0"
    assert name == "workspace_read" and arguments["path"] == "fixture.txt"
    assert set(arguments) <= {"path", "offset", "limit"}
    assert follow["model"] == initial["model"] and follow["stream"] is True and "tool_choice" not in follow
    assert follow["messages"][:2] == [system, user]
    assistant, result = follow["messages"][2:]
    assert assistant["role"] == "assistant" and assistant["content"] == initial_text
    repeated, = assistant["tool_calls"]
    assert repeated["id"] == call_id and repeated["function"]["name"] == name
    assert json.loads(repeated["function"]["arguments"]) == arguments
    contents = f"1: {value}\n"
    assert result == {"role": "tool", "tool_call_id": call_id, "content": contents}
    final_text, finish, further_calls = reply(last)
    assert finish == "stop" and not further_calls and value in final_text
    assert all(not e.get("agent_id") and e["type"] not in ("approval", "error") for e in events)
    actions = [e for e in events if e["type"].startswith("tool_")]
    start, end = actions
    assert [start["type"], end["type"]] == ["tool_start", "tool_result"]
    assert start["id"] == end["id"] == call_id and start["tool"] == end["tool"] == name
    assert start["arguments"] == arguments and end["text"] == contents
    assert [e for e in events if e["type"] == "done"] == [events[-1]]
    assert events[-1] == {"type": "done", "text": initial_text + final_text}
    start_at, end_at = events.index(start), events.index(end)
    assert "".join(e["text"] for e in events[:start_at] if e["type"] == "text") == initial_text
    assert not any(e["type"] == "text" for e in events[start_at:end_at])
    assert "".join(e["text"] for e in events[end_at:] if e["type"] == "text") == final_text
    return dict(path=arguments["path"], callID=call_id, toolResult=contents, finalAnswer=final_text)


if __name__ == "__main__":
    capture = Path(sys.argv[1])
    observer = runpy.run_path(str(Path(__file__).with_name("wire.py")))
    value = (capture.parent / "expected-value").read_text().strip()
    events = [json.loads(line) for line in (capture.parent / "read.stdout").read_bytes().splitlines()]
    print(json.dumps(verify(observer["conversations"](capture), events, sys.argv[2], value)))
