"""Ask a local Ollama vision model about a fresh frame from a Go2 front camera."""

import argparse
import base64
import json
import subprocess
import sys
import tempfile
from urllib.error import HTTPError
from urllib.request import Request, urlopen


def snapshot(device, camera):
    stream = ["wendy", "device", "camera", "view", "--device", device,
              "--stable-id", camera, "--non-interactive", "--stdout"]
    decode = ["ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "h264",
              "-i", "pipe:0", "-frames:v", "1", "-vf", "scale=960:-2",
              "-f", "image2pipe", "-c:v", "mjpeg", "pipe:1"]
    with tempfile.TemporaryFile() as errors, subprocess.Popen(
        stream, stdout=subprocess.PIPE, stderr=errors
    ) as source:
        try:
            frame = subprocess.run(decode, stdin=source.stdout, capture_output=True, timeout=20)
        finally:
            source.stdout.close()
            source.terminate()
            try:
                source.wait(timeout=2)
            except subprocess.TimeoutExpired:
                source.kill()
        if frame.returncode or not frame.stdout.startswith(b"\xff\xd8"):
            errors.seek(0)
            detail = errors.read().decode(errors="replace").strip()
            raise ValueError(f"No Go2 camera frame. {detail or frame.stderr.decode(errors='replace')}")
        return frame.stdout


def ask(args, question):
    image = base64.b64encode(snapshot(args.device, args.camera)).decode("ascii")
    messages = [
        {"role": "system", "content": "Answer briefly from the supplied camera image. "
         "Say when something is unclear. A single image does not measure distance."},
        {"role": "user", "content": question, "images": [image]},
    ]
    payload = {"model": args.model, "messages": messages, "stream": False,
               "options": {"temperature": 0}}
    request = Request("http://127.0.0.1:11434/api/chat", data=json.dumps(payload).encode(),
                      headers={"Content-Type": "application/json"})
    try:
        with urlopen(request, timeout=120) as response:
            answer = json.load(response)["message"]["content"].strip()
    except HTTPError as error:
        raise ValueError(f"Ollama returned {error.code}: {error.read().decode(errors='replace')}") from error
    if not answer:
        raise ValueError("Ollama returned an empty answer.")
    return answer


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--device", required=True, help="Wendy gateway address or device name")
    parser.add_argument("--camera", required=True, help="Go2 stable ID from wendy device camera list")
    parser.add_argument("--model", default="qwen3-vl:4b-instruct", help="Installed Ollama vision model")
    parser.add_argument("question", nargs="?", help="Ask once, or omit to ask questions interactively")
    args = parser.parse_args()
    if args.question is None:
        print(f"Go2 front camera · {args.model} on this computer")
        print("Each question takes a new snapshot. Type /quit to finish.")
    while True:
        question = args.question if args.question is not None else input("\nAsk Go2 > ").strip()
        if question == "/quit":
            return 0
        try:
            if question.strip():
                print(ask(args, question), flush=True)
        except (OSError, ValueError, KeyError, subprocess.TimeoutExpired) as error:
            print(f"Could not answer: {error}", file=sys.stderr)
            if args.question is not None:
                return 1
        if args.question is not None:
            return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (KeyboardInterrupt, EOFError):
        print()
