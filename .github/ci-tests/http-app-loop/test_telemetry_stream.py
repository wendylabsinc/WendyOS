"""Offline transcript-oracle controls; SDK ingestion is tested by the Linux scenario."""
from copy import deepcopy
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
import uuid

from telemetry_stream import App, COUNTER, DURATION, exclude_peer, rows, verify_replay, verify_stream


class CorrelationTests(unittest.TestCase):
    def setUp(self):
        self.app = App("e2e-" + str(uuid.uuid4()), 8000, str(uuid.uuid4()))
        self.responses = []
        self.rows = []
        self.replay = []
        resource = {"service.name": self.app.name+"_web", "wendy.app.name": self.app.name,
                    "service.instance.id": self.app.instance, "telemetry.sdk.version":"1.45.2"}
        base = dict(service=resource["service.name"], resource=resource)
        ts = "2026-11-30T12:00:00Z"
        for n in (1, 2):
            nonce, trace, span = str(uuid.uuid4()), uuid.uuid4().hex, uuid.uuid4().hex[:16]
            elapsed = 2*n
            self.responses.append(dict(nonce=nonce, elapsedNs=elapsed, traceId=trace, spanId=span))
            log = dict(type="log", attributes={"request.nonce":nonce}, body="computed digest "+nonce,
                       timestamp=ts, timestampNano=1, severity="INFO", severityNumber=9, **base)
            self.rows.extend([log, dict(type="span", attributes={"request.nonce":nonce}, traceId=trace,
                spanId=span, name="GET /digest", kind="SPAN_KIND_SERVER", status={"code":"STATUS_CODE_OK"},
                startTime=ts,endTime=ts,startTimeNano=1,endTimeNano=1+elapsed,durationMs=elapsed/1e6,**base),
                dict(type="metric", name=COUNTER, timestamp=ts, value=n, metricType="sum",unit="{request}",**base),
                dict(type="metric", name=DURATION, timestamp=ts, value=(n+1)/1e6,
                     metricType="histogram",unit="ms",**base)])
            self.replay.append(log)

    def test_completed_and_missing(self):
        self.assertTrue(verify_stream(self.rows, self.app, self.responses))
        for i in range(4,8):
            with self.subTest(missing=i):
                self.assertFalse(verify_stream(self.rows[:i]+self.rows[i+1:], self.app,self.responses))

    def test_invalid_records(self):
        for i,key,bad in [(0,"severityNumber",17),(0,"service","foreign"),(0,"body","stale"),
                          (1,"traceId","0"*32),(1,"spanId","0"*16),(1,"parentSpanId","7"*16),
                          (1,"endTimeNano",1),(2,"value",2),(3,"value",float("nan")),
                          (6,"metricType","gauge"),(7,"value",4e-6),(7,"unit","s")]:
            with self.subTest(i=i,key=key):
                sample=deepcopy(self.rows)
                sample[i][key]=bad
                with self.assertRaises(ValueError):
                    verify_stream(sample,self.app,self.responses)
        with self.assertRaises(ValueError):
            verify_stream(self.rows+[self.rows[0]],self.app,self.responses)
        sample=deepcopy(self.rows)
        sample[2]["resource"]["wendy.app.name"]="foreign"
        with self.assertRaises(ValueError):
            verify_stream(sample,self.app,self.responses)

    def test_final_peer_and_replay(self):
        peer = App("e2e-" + str(uuid.uuid4()),8001,str(uuid.uuid4()))
        exclude_peer(self.rows,peer,[])
        with self.assertRaises(ValueError):
            exclude_peer(self.rows+[{"body":"leaked "+peer.instance}],peer,[])
        verify_replay(self.replay,self.app,self.responses)
        for records in [self.replay[::-1],self.replay[:1],self.replay+self.replay[:1],
                        [self.replay[0],dict(self.replay[1],service=peer.name)]]:
            with self.assertRaises(ValueError):
                verify_replay(records,self.app,self.responses)
        with TemporaryDirectory() as d:
            path=Path(d)/"stream"
            path.write_bytes(b'{}\n{"trailing":')
            self.assertEqual(rows(path),[{}])
            with self.assertRaises(ValueError):
                rows(path,final=True)


if __name__ == "__main__":
    unittest.main()
