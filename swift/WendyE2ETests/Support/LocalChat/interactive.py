"""Drive Enter and /quit on the isolated Wendy terminal and preserve its rendered frames."""

import hashlib
import json
import os
import pty
import select
import subprocess
import sys
import termios
import time

ROWS, COLUMNS = 48, 128
WHEELS = {
    "pyte-0.8.2-py3-none-any.whl": "85db42a35798a5aafa96ac4d8da78b090b2c933248819157fc0e6f78876a0135",
    "wcwidth-0.2.13-py2.py3-none-any.whl": "3da69048e4540d84af32131829ff948f1e022c1c6bdb8d6102117aac784f6859",
}


def emulator(directory):
    for name, digest in WHEELS.items():
        path = directory / name
        if hashlib.sha256(path.read_bytes()).hexdigest() != digest:
            raise ValueError(f"unexpected terminal dependency {path}")
        sys.path.insert(0, str(path))
    import pyte

    return pyte


def phase(display, prompt):
    """Read the transcript and status from their separate regions of the current screen."""
    rows = [line.strip() for line in display]
    if not (rows[0].endswith("fleet · ollama · qwen2.5:0.5b") and "WENDY CHAT" in rows[0]):
        return None
    viewport, status = rows[4:-7], rows[-7]
    idle = status == "Ready · mic muted" and "Enter send" in rows[-1]
    if idle and "You" not in viewport and "Build something with Wendy" in viewport:
        return "ready", ""
    if "You" not in viewport:
        return None
    start = viewport.index("You")
    if viewport[start + 1 : start + 4] != [prompt, "", "Wendy"]:
        return None
    answer = " ".join(" ".join(viewport[start + 4 :]).split())
    if answer and idle:
        return "complete", answer
    if answer and "Responding · mic muted" in status and "Enter queue" in rows[-1]:
        return "streaming", answer
    return None


def verify_answer(observation, wire):
    full_text = " ".join("".join(wire["chunks"]).split())
    partial = observation["partial"]
    if not (partial and full_text.startswith(partial) and len(partial) < len(full_text)):
        raise ValueError("active assistant frame is not a proper prefix of the provider text")
    if observation["answer"] != full_text:
        raise ValueError("idle assistant frame differs from the provider text")


def run(command, prompt, wheels, out, shutdown):
    pyte = emulator(wheels)
    screen = pyte.Screen(COLUMNS, ROWS)
    stream = pyte.ByteStream(screen)
    master, slave = pty.openpty()
    try:
        termios.tcsetwinsize(slave, (ROWS, COLUMNS))
        original = termios.tcgetattr(slave)
        start = time.monotonic()
        deadline = start + 180
        with (
            (out / "terminal.bin").open("xb", buffering=0) as raw,
            (out / "terminal.events").open("x") as events,
        ):
            proc = subprocess.Popen(
                command, stdin=slave, stdout=slave, stderr=slave, start_new_session=True
            )
            try:

                def record(action):
                    print(
                        json.dumps([time.monotonic() - start, raw.tell(), action]),
                        file=events,
                        flush=True,
                    )

                def send(data):
                    if os.write(master, data) != len(data):
                        raise OSError("short terminal write")

                def read(timeout):
                    if not select.select([master], [], [], timeout)[0]:
                        return False
                    data = os.read(master, 65536)
                    if not data or raw.tell() + len(data) > 4 << 20:
                        raise ValueError("unexpected terminal EOF or output cap")
                    raw.write(data)
                    sys.stdout.buffer.write(data)
                    sys.stdout.buffer.flush()
                    stream.feed(data)
                    return True

                screen.write_process_input = lambda value: send(value.encode())
                expected = iter(["ready", "streaming", "complete"])
                waiting = next(expected)
                observation = {}
                while proc.poll() is None:
                    if time.monotonic() >= deadline:
                        raise TimeoutError(f"waiting for interactive {waiting or 'exit'}")
                    if not read(0.05) or not waiting:
                        continue
                    # Bubble Tea parks the cursor at the start of the final row after painting.
                    if (screen.cursor.x, screen.cursor.y) != (0, ROWS - 1):
                        continue
                    lines = screen.display
                    current = phase(lines, prompt)
                    if current is None or current[0] != waiting:
                        continue
                    label, answer = current
                    (out / (label + ".screen")).write_text("\n".join(lines) + "\n")
                    record(label)
                    if label == "ready":
                        assert not termios.tcgetattr(slave)[3] & termios.ICANON
                        send(prompt.encode() + b"\r")
                        record("Enter")
                    elif label == "streaming":
                        observation["partial"] = answer
                    else:
                        observation["answer"] = answer
                        send(b"/quit\r")
                        record("/quit Enter")
                        deadline = min(deadline, time.monotonic() + 12)
                    waiting = next(expected, None)
                while read(0):
                    if time.monotonic() > deadline:
                        raise TimeoutError("terminal output survived CLI exit")
                record("exit")
                restored = termios.tcgetattr(slave)
                observation.update(exit=proc.returncode, termios_restored=restored == original)
                (out / "terminal.json").write_text(json.dumps(observation, indent=2) + "\n")
                assert waiting is None and proc.returncode == 0 and restored == original
            finally:
                shutdown(proc, 15)
    finally:
        os.close(slave)
        os.close(master)
