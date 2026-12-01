"""Small instrumented HTTP application used by the local telemetry-stream spec."""
import hashlib
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import math
import os
import time
import uuid

from opentelemetry._logs import SeverityNumber
from opentelemetry.exporter.otlp.proto.grpc._log_exporter import OTLPLogExporter
from opentelemetry.exporter.otlp.proto.grpc.metric_exporter import OTLPMetricExporter
from opentelemetry.exporter.otlp.proto.grpc.trace_exporter import OTLPSpanExporter
from opentelemetry.sdk._logs import LoggerProvider
from opentelemetry.sdk._logs.export import SimpleLogRecordProcessor
from opentelemetry.sdk.metrics import MeterProvider
from opentelemetry.sdk.metrics.export import PeriodicExportingMetricReader
from opentelemetry.sdk.resources import Resource
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.trace import SpanKind, Status, StatusCode

instance = str(uuid.uuid4())
resource = Resource.create({"service.instance.id": instance})
traces = TracerProvider(resource=resource)
traces.add_span_processor(SimpleSpanProcessor(OTLPSpanExporter(timeout=2)))
logs = LoggerProvider(resource=resource)
logs.add_log_record_processor(SimpleLogRecordProcessor(OTLPLogExporter(timeout=2)))
reader = PeriodicExportingMetricReader(OTLPMetricExporter(timeout=2), export_interval_millis=math.inf)
meters = MeterProvider(resource=resource, metric_readers=[reader])
tracer = traces.get_tracer("http-app")
logger = logs.get_logger("http-app")
meter = meters.get_meter("http-app")
requests = meter.create_counter("app.digest.requests", unit="{request}")
duration = meter.create_histogram("app.digest.duration", unit="ms")


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.server.requests += 1
        data = dict(app=os.environ["WENDY_APP_ID"], instance=instance, version="1.0.0",
                    requests=self.server.requests, burstBytesPerStream=0)
        if self.path.startswith("/digest/"):
            nonce = self.path.removeprefix("/digest/")
            if str(uuid.UUID(nonce)) != nonce:
                self.send_error(400)
                return
            with tracer.start_as_current_span("GET /digest", kind=SpanKind.SERVER) as span:
                start = time.monotonic_ns()
                digest = hashlib.sha256(nonce.encode()).hexdigest()
                elapsed = time.monotonic_ns() - start
                span.set_attribute("request.nonce", nonce)
                span.set_status(Status(StatusCode.OK))
                context = span.get_span_context()
                self.server.digests += 1
                logger.emit(timestamp=time.time_ns(), body="computed digest " + nonce, severity_number=SeverityNumber.INFO,
                            severity_text="INFO", attributes={"request.nonce": nonce})
                requests.add(1)
                duration.record(elapsed / 1e6)
                data.update(nonce=nonce, digest=digest, elapsedNs=elapsed, ordinal=self.server.digests,
                            traceId=f"{context.trace_id:032x}", spanId=f"{context.span_id:016x}")
            meters.force_flush(timeout_millis=3000)
        elif self.path != "/ready":
            self.send_error(404)
            return
        raw = json.dumps(data).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def log_message(self, *_):
        pass


server = HTTPServer(("0.0.0.0", int(os.environ["E2E_HTTP_PORT"])), Handler)
server.requests = server.digests = 0
server.serve_forever()
