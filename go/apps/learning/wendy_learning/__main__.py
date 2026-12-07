import argparse
import json
import logging
import os
from pathlib import Path
import signal
import threading

from .contracts import MAX_DOCUMENT, canonical, parse_json
from .http import Server
from .network import Announcement, Client, discover, interface_ipv4
from .recording import Recorder
from .service import LearningService
from .store import Store


def main():
    parser = argparse.ArgumentParser(description="Train and run scoped CPU models using Wendy Data and Wendy Net")
    sub = parser.add_subparsers(dest="command", required=True)
    serve = sub.add_parser("serve")
    serve.add_argument("--listen", default="0.0.0.0")
    serve.add_argument("--port", type=int, default=8099)
    serve.add_argument("--data-dir", default="/data")
    serve.add_argument("--device", default=os.environ.get("LEARNING_DEVICE"))
    serve.add_argument("--interface", default="eth0")
    serve.add_argument("--no-advertise", action="store_true")
    find = sub.add_parser("discover")
    find.add_argument("--seconds", type=float, default=3.)
    find.add_argument("--address")
    call = sub.add_parser("request")
    call.add_argument("--url", required=True)
    call.add_argument("--token-env", default="LEARNING_TOKEN")
    call.add_argument("--json-file", type=Path)
    call.add_argument("path")
    from .watch import add_commands, run as run_watch
    add_commands(sub)
    args = parser.parse_args()
    if args.command in ("learn", "label"):
        run_watch(args)
        return
    if args.command == "discover":
        print(json.dumps(discover(args.seconds, args.address), indent=2))
        return
    if args.command == "request":
        value = None
        if args.json_file:
            with args.json_file.open("rb") as source:
                value = parse_json(source.read(MAX_DOCUMENT + 1))
        result = Client(args.url, os.environ.get(args.token_env)).request(args.path, value)
        print(json.dumps(result, indent=2))
        return
    logging.basicConfig(level=logging.INFO)
    streams = os.environ.get("WENDY_DATA_STREAM_DIR")
    if not streams or not args.device:
        parser.error("serving requires WENDY_DATA_STREAM_DIR and an explicit device identity")
    recorder = Recorder(streams, args.device)
    store = Store(args.data_dir)
    server, announcement, thread = None, None, None
    stopped = threading.Event()
    for sig in (signal.SIGINT, signal.SIGTERM):
        signal.signal(sig, lambda *_: stopped.set())
    try:
        service = LearningService(store, recorder)
        from .network import trainer_selector
        trainer = trainer_selector(os.environ.get("LEARNING_TRAINER_DEVICE"), os.environ.get("LEARNING_PEER_TOKEN"), args.interface)
        server = Server((args.listen, args.port), service, os.environ.get("LEARNING_TOKEN"),
                        os.environ.get("LEARNING_PEER_TOKEN"), trainer=trainer)
        if not args.no_advertise:
            announcement = Announcement(interface_ipv4(args.interface), server.server_port, args.device)
        thread = threading.Thread(target=server.serve_forever, name="learning-http")
        thread.start()
        logging.info("learning service listening on port %d", server.server_port)
        stopped.wait()
    finally:
        if announcement:
            announcement.close()
        if server:
            if thread:
                server.shutdown()
            server.server_close()
        if thread:
            thread.join()
        store.close()


if __name__ == "__main__":
    main()
