"""Bounded app API carried by Wendy Net's admitted service transport."""

import base64
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import logging
import queue
import secrets
import threading
from urllib.parse import unquote, urlsplit

from .contracts import FAMILIES, MAX_DOCUMENT, SCHEMA, canonical, exact_fields, parse_json
from .recording import read_export
from .store import Conflict
from .autonomy import Autonomy
from .sources import register


class Jobs:
    def __init__(self, service):
        self.service = service
        self.queue = queue.Queue(maxsize=1)
        self.lock = threading.Lock()
        self.service.store.recover_jobs()
        self.thread = threading.Thread(target=self.run, name="learning-trainer", daemon=True)
        self.thread.start()

    def submit(self, job_id, request):
        exact_fields(request, ("dataset_sha256", "options"))
        if not isinstance(request["options"], dict) or set(request["options"]) - {"seed", "epochs", "max_seconds", "ridge"}:
            raise ValueError("unknown training options")
        # Ensure an unavailable dataset never reserves a job.
        self.service.store.get("dataset", request["dataset_sha256"])
        with self.lock:
            if self.queue.full():
                # Retries of already admitted jobs remain observable while busy.
                try:
                    previous = self.service.store.job(job_id)
                except ValueError:
                    raise Conflict("training queue is full") from None
                if previous["request"] != request:
                    raise Conflict("job id already names a different request")
                return previous
            job, created = self.service.store.create_job(job_id, request)
            if created:
                self.queue.put_nowait(job_id)
            return job

    def run(self):
        while True:
            job_id = self.queue.get()
            if job_id is None:
                self.queue.task_done()
                return
            try:
                job = self.service.store.update_job(job_id, "running")
                candidate = self.service.train(job["request"]["dataset_sha256"], job["request"]["options"])
                self.service.store.update_job(job_id, "complete", candidate_sha256=candidate)
            except Exception as error:
                logging.exception("training job failed")
                self.service.store.update_job(job_id, "failed", error=str(error)[:1024])
            finally:
                self.queue.task_done()

    def close(self):
        self.queue.put(None)
        self.thread.join()


class Server(ThreadingHTTPServer):
    daemon_threads = False
    block_on_close = True

    def __init__(self, address, service, token, peer_token=None, trainer=None):
        if not isinstance(token, str) or len(token) < 32 or peer_token is not None and len(peer_token) < 32:
            raise ValueError("learning API tokens must contain at least 32 characters")
        self.service, self.token, self.peer_token = service, token, peer_token
        self.requests = threading.BoundedSemaphore(16)
        self.jobs = Jobs(service)
        self.autonomy = Autonomy(service, trainer=trainer, start=False)
        try:
            super().__init__(address, Handler)
        except BaseException:
            self.jobs.close()
            raise
        self.autonomy.thread = threading.Thread(target=self.autonomy.run, name="learning-autonomy", daemon=True)
        self.autonomy.thread.start()

    def process_request(self, request, address):
        if not self.requests.acquire(blocking=False):
            request.close()
            return
        try:
            super().process_request(request, address)
        except BaseException:
            self.requests.release()
            raise

    def process_request_thread(self, request, address):
        try:
            super().process_request_thread(request, address)
        finally:
            self.requests.release()

    def server_close(self):
        super().server_close()
        self.autonomy.close()
        self.jobs.close()


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def setup(self):
        super().setup()
        self.connection.settimeout(15.)

    def log_message(self, format_, *args):
        # Avoid logging URLs or request bodies containing peer configuration.
        logging.info("learning HTTP response %s", args[1] if len(args) > 1 else "closed")

    def respond(self, status, value):
        raw = canonical(value)
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(raw)

    def authenticate(self):
        supplied = self.headers.get("Authorization", "")
        if secrets.compare_digest(supplied, "Bearer " + self.server.token):
            return "owner"
        if self.server.peer_token and secrets.compare_digest(supplied, "Bearer " + self.server.peer_token):
            return "peer"
        raise PermissionError("learning API authorization required")

    def body(self):
        if self.headers.get("Transfer-Encoding") or len(self.headers.get_all("Content-Length", [])) != 1:
            raise ValueError("one Content-Length and no transfer encoding are required")
        length = int(self.headers["Content-Length"])
        if not 0 < length <= MAX_DOCUMENT:
            raise ValueError("request exceeds byte budget")
        raw = self.rfile.read(length)
        if len(raw) != length:
            raise ValueError("truncated request")
        return raw

    def do_GET(self):
        self.handle_api("GET")

    def do_POST(self):
        self.handle_api("POST")

    def handle_api(self, method):
        try:
            role = self.authenticate()
            parsed = urlsplit(self.path)
            if parsed.query or parsed.fragment:
                raise ValueError("query parameters are not supported")
            path = parsed.path
            peer_allowed = (path in ("/healthz", "/v1/capabilities", "/v1/datasets/import", "/v1/jobs")
                            or path.startswith("/v1/jobs/") or path.startswith("/v1/artifacts/candidate/"))
            if role == "peer" and not peer_allowed:
                raise PermissionError("peer training access cannot activate models or read source records")
            service = self.server.service
            if method == "GET":
                if path == "/healthz":
                    return self.respond(200, {"schema": SCHEMA, "status": "running"})
                if path == "/v1/capabilities":
                    return self.respond(200, {"schema": SCHEMA, "families": FAMILIES, "device": service.recorder.device,
                                              "max_dataset_bytes": MAX_DOCUMENT, "training_slots": 1})
                if path == "/v1/state":
                    return self.respond(200, service.store.inventory())
                if path == "/v1/sources":
                    return self.respond(200, {"sources": self.server.autonomy.sources()})
                if path == "/v1/learn":
                    return self.respond(200, {"requests": service.store.automatic_list("request")})
                if path.startswith("/v1/learn/"):
                    return self.respond(200, self.server.autonomy.get(unquote(path[len("/v1/learn/"):])))
                if path.startswith("/v1/jobs/"):
                    return self.respond(200, service.store.job(unquote(path[len("/v1/jobs/"):])))
                if path.startswith("/v1/artifacts/"):
                    pieces = path.split("/")
                    if len(pieces) != 5:
                        raise ValueError("artifact path requires kind and digest")
                    return self.respond(200, service.store.get(pieces[3], pieces[4]))
                return self.respond(404, {"error": "unknown endpoint"})
            raw = self.body()
            if path == "/v1/records/import":
                device = self.headers.get("X-Wendy-Source-Device", "")
                records = list(read_export(io.BytesIO(raw), device, service.recorder.pb))
                service.store.put_records([(ref, payload) for ref, payload, _ in records])
                return self.respond(200, {"imported": len(records)})
            body = parse_json(raw)
            if path == "/v1/learn":
                return self.respond(202, self.server.autonomy.submit(body))
            if path.startswith("/v1/learn/"):
                key, _, action = path[len("/v1/learn/"):].rpartition("/")
                if action == "label":
                    exact_fields(body, ("input", "target"))
                    return self.respond(201, self.server.autonomy.feedback(unquote(key), body["input"], body["target"]))
                if action == "control":
                    exact_fields(body, ("enabled",))
                    return self.respond(200, self.server.autonomy.enable(unquote(key), body["enabled"]))
                raise ValueError("unknown learning request action")
            if path == "/v1/sources":
                exact_fields(body, ("task", "name"))
                if not isinstance(body["name"], str) or not 1 <= len(body["name"]) <= 256:
                    raise ValueError("source name requires 1..256 characters")
                with self.server.autonomy.lock:
                    source = register(service, body["task"], body["name"])
                    if source is None:
                        raise ValueError("managed task names cannot register sources")
                    service.record("lifecycle", {"schema": SCHEMA + ".binding-intent", "task": source["task"], "name": source["name"]})
                    self.server.autonomy.indexer.rescan()
                self.server.autonomy.wake.set()
                return self.respond(201, source)
            if path == "/v1/datasets/import":
                return self.respond(201, {"sha256": service.import_dataset(body)})
            if path == "/v1/datasets/materialize":
                exact_fields(body, ("task", "examples"))
                return self.respond(201, {"sha256": service.materialize(body["task"], body["examples"])})
            if path == "/v1/candidates/import":
                return self.respond(201, {"sha256": service.import_candidate(body)})
            if path == "/v1/bind":
                exact_fields(body, ("task", "expected_revision"))
                return self.respond(200, service.bind(body["task"], body["expected_revision"]))
            if path == "/v1/jobs":
                exact_fields(body, ("id", "dataset_sha256", "options"))
                job = self.server.jobs.submit(body["id"], {"dataset_sha256": body["dataset_sha256"], "options": body["options"]})
                return self.respond(202, job)
            if path == "/v1/activate":
                exact_fields(body, ("candidate_sha256", "expected_revision", "gate"))
                return self.respond(200, service.activate(body["candidate_sha256"], body["expected_revision"], body["gate"]))
            if path == "/v1/records":
                exact_fields(body, ("stream", "value"))
                if body["stream"] not in ("inputs", "labels", "media"):
                    raise ValueError("clients can write only input, label, and media records")
                return self.respond(201, {"reference": service.record(body["stream"], body["value"])})
            if path == "/v1/predict":
                exact_fields(body, ("task", "input", "reference"))
                return self.respond(200, service.predict(body["task"], body["input"], body["reference"]))
            self.respond(404, {"error": "unknown endpoint"})
        except PermissionError as error:
            self.close_connection = True
            self.respond(403, {"error": str(error)})
        except Conflict as error:
            self.close_connection = True
            self.respond(409, {"error": str(error)})
        except (ValueError, KeyError, TypeError) as error:
            self.close_connection = True
            self.respond(400, {"error": str(error)[:1024]})
        except OSError:
            self.close_connection = True
            self.respond(503, {"error": "recording or local storage unavailable"})
        except Exception:
            logging.exception("learning request failed")
            self.close_connection = True
            self.respond(500, {"error": "learning request failed"})
