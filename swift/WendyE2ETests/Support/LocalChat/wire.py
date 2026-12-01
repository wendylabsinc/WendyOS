"""Read the private tcpdump trace, without making a request or supplying any response."""

import collections
import json
import struct
import sys
import zlib
from pathlib import Path


def reassemble(parts):
    result = bytearray()
    base = min(parts)
    for seq, data in sorted(parts.items()):
        i = seq - base
        if i > len(result):
            raise ValueError("capture gap")
        overlap = min(len(data), len(result) - i)
        if result[i : i + overlap] != data[:overlap]:
            raise ValueError("inconsistent TCP retransmit")
        result.extend(data[overlap:])
    return bytes(result)


def conversations(path):
    streams = collections.defaultdict(lambda: [{}, {}])
    closed = set()
    with path.open("rb") as f:
        header = f.read(24)
        assert header[:4] in (b"\xd4\xc3\xb2\xa1", b"\xa1\xb2\xc3\xd4")
        endian = "<" if header[0] == 212 else ">"
        assert struct.unpack_from(endian + "I", header, 20)[0] == 1
        while packet := f.read(16):
            _, _, size, original = struct.unpack(endian + "4I", packet)
            assert size == original and 14 <= size <= 262144
            data = f.read(size)
            assert len(data) == size
            if data[12:14] != b"\x08\x00":
                continue
            ip = data[14:]
            assert ip[0] >> 4 == 4 and ip[9] == 6 and ip[12:20] == b"\x7f\0\0\1" * 2
            tcp = ip[4 * (ip[0] & 15) : (struct.unpack_from("!H", ip, 2)[0] or len(ip))]
            src, dst, seq = struct.unpack_from("!HHI", tcp)
            assert 11434 in (src, dst)
            port = dst if src == 11434 else src
            if src != 11434 and tcp[13] & 5:
                closed.add(port)
            body = tcp[4 * (tcp[12] >> 4) :]
            if body:
                buf = streams[port][int(src == 11434)]
                if seq in buf and len(buf[seq]) > len(body):
                    assert buf[seq].startswith(body)
                else:
                    assert body.startswith(buf.get(seq, b""))
                    buf[seq] = body
    for port, (request, response) in streams.items():
        if not request:
            continue
        req = reassemble(request)
        if req.startswith(b"POST /v1/chat/completions "):
            assert response
            yield req, reassemble(response), port in closed


def entity(http, partial=False):
    header, body = http.split(b"\r\n\r\n", 1)
    fields = dict(
        (k.lower(), v.strip().lower())
        for k, v in (line.split(b":", 1) for line in header.split(b"\r\n")[1:])
    )
    if fields.get(b"transfer-encoding") == b"chunked":
        output = bytearray()
        while True:
            line, marker, rest = body.partition(b"\r\n")
            if not marker:
                assert partial
                break
            n = int(line.split(b";")[0], 16)
            output.extend(rest[:n])
            if len(rest) < n + 2:
                assert partial
                break
            assert rest[n : n + 2] == b"\r\n"
            body = rest[n + 2 :]
            if n == 0:
                break
        body = bytes(output)
    elif b"content-length" in fields:
        assert len(body) == int(fields[b"content-length"]) or partial
    if fields.get(b"content-encoding") == b"gzip":
        body = zlib.decompressobj(16 + zlib.MAX_WBITS).decompress(body)
    return fields, body


def observe(path, prompt, interrupted):
    ((request, response, closed),) = conversations(path)
    document = json.loads(entity(request)[1])
    assert document["stream"] is True and document["stream_options"]["include_usage"] is True
    system, user = document["messages"]
    assert system["role"] == "system" and system["content"]
    assert user == {"role": "user", "content": prompt}
    assert document["tools"] and document["max_tokens"] == 256
    assert response.startswith(b"HTTP/1.1 200 ")
    fields, body = entity(response, partial=interrupted)
    assert b"text/event-stream" in fields[b"content-type"]
    chunks, finishes, usage, done = [], [], None, False
    for line in body.split(b"\n")[:-1]:
        if not line.startswith(b"data:"):
            continue
        frame = line[5:].strip()
        assert not done
        if frame == b"[DONE]":
            done = True
            continue
        event = json.loads(frame)
        # Ollama may flush an empty, model-less delta on interruption.
        if event["model"] != document["model"]:
            assert interrupted and event["model"] == "" and not event.get("usage")
            assert all(
                c["delta"] == {"content": ""} and not c.get("finish_reason")
                for c in event["choices"]
            )
        if event.get("usage"):
            assert usage is None
            usage = event["usage"]
        for choice in event["choices"]:
            assert not choice["delta"].get("tool_calls")
            if choice["delta"].get("content"):
                chunks.append(choice["delta"]["content"])
            if choice.get("finish_reason"):
                finishes.append(choice["finish_reason"])
    assert chunks
    if interrupted:
        assert closed and not finishes and not done and usage is None
    else:
        assert finishes == ["stop"] and done and usage is not None
    return dict(
        model=document["model"],
        chunks=chunks,
        finishes=finishes,
        closed=closed,
        done=done,
        usage=usage,
    )


if __name__ == "__main__":
    print(json.dumps(observe(Path(sys.argv[1]), sys.argv[2], sys.argv[3] == "cancel")))
