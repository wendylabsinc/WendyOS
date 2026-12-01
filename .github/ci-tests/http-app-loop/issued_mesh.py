"""One recorded operator journey on two previously enrolled and bootstrapped Agents."""
import contextlib
import ctypes
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import selectors
import shutil
import signal
import stat
import socket
import subprocess
import sys
import time
import uuid

APP = "com.example.learn-mdns-publisher"
PORT = 18081
INSTANCE = r"Workshop API [0-9a-f]{8}"


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def eventually(observe, seconds, label):
    end = time.monotonic() + seconds
    while True:
        value = observe()
        if value:
            return value
        if time.monotonic() >= end:
            raise TimeoutError(label)
        time.sleep(0.5)


def selected_devices(view, principals):
    mesh = view.get("meshDiscovery") or {}
    if mesh.get("state") != "ready" or mesh.get("truncated"):
        return None
    result = {}
    for principal in principals:
        parts = principal.split("/")
        selector = f"mesh://{parts[-3]}/{parts[-1]}"
        rows = [r for r in view.get("meshDevices", []) if r.get("principal") == principal]
        if len(rows) != 1:
            return None
        row, = rows
        require(row["selector"] == selector and row["tenant"] == parts[-3]
                and row["device"] == parts[-1], "directory identity mismatch")
        if row["expiresAtUnixMs"] <= time.time()*1000:
            return None
        result[principal] = selector
    return result


def direct_route(topology, reporter, peer):
    require(topology["selfPrincipal"] == reporter, "wrong topology reporter")
    if (not topology["runtimeAvailable"] or topology["truncated"]
            or not -1000 <= time.time()*1000-int(topology["capturedAtUnixMs"]) <= 10000):
        return False
    links = {link["linkId"] for link in topology["peers"]
             if link["principal"] == peer and link["transport"] == "ethernet"}
    return any(r["linkId"] in links and r["originPrincipal"] == peer and r["nextHopPrincipal"] == peer
               and not r["local"] and not r["unreachable"] and r["originAuthorized"]
               and int(r["signedRouteExpiresAtUnixMs"]) > time.time()*1000 for r in topology["routes"])


def service_rows(view, principal, selector):
    if (view["state"] != "ready" or view.get("truncated")
            or not -1000 <= time.time()*1000-view.get("capturedAtUnixMs", 0) <= 10000):
        return None
    rows = [s for s in view["services"] if s["principal"] == principal and s["app"] == APP and s["type"] == "_http._tcp"]
    require(all(s["selector"] == selector for s in rows), "catalogue owner mismatch")
    return rows


def fetch(path):
    conn = http.client.HTTPConnection("127.0.0.1", PORT, timeout=5)
    try:
        conn.request("GET", path, headers={"Connection": "close"})
        res = conn.getresponse()
        data = res.read(4097)
        require(len(data) <= 4096 and res.status == 200 and int(res.getheader("Content-Length")) == len(data),
                "forward returned an incomplete or non-successful HTTP response")
        return data
    finally:
        conn.close()


def response_oracle(instance, log):
    # miekg/dns exposes spaces in a wire label as backslash-space. Compare
    # the complete decoded label with the app's independently logged name.
    instance = instance.replace(r"\ ", " ")
    require(re.fullmatch(INSTANCE, instance), "unexpected demo instance")
    require(re.search(r"Advertising " + re.escape(instance) + r"\._http\._tcp\.local\. at [0-9.]+:8080\b", log),
            "publisher registration log does not match the discovered instance")
    return json.dumps({"instance": instance, "status": "ok"}).encode()


def adopted_children():
    return [int(pid) for pid in Path("/proc/thread-self/children").read_text().split()]


def own_detached_children():
    # PR_SET_CHILD_SUBREAPER makes this single-purpose driver the reaper
    # when the short-lived connecting CLI exits. Only exact children are waited.
    libc = ctypes.CDLL(None, use_errno=True)
    if libc.prctl(36, 1, 0, 0, 0) != 0:
        raise OSError(ctypes.get_errno(), "setting child subreaper")
    require(not adopted_children(), "unexpected initial child")


def operator_birth(pid, cli, env):
    proc = Path("/proc") / str(pid)
    fields = (proc / "stat").read_text().rsplit(")", 1)[1].split()
    require(int(fields[1]) == os.getpid() and proc.stat().st_uid == os.getuid()
            and (proc / "exe").samefile(cli), "unexpected adopted executable or parent")
    argv = (proc / "cmdline").read_bytes().rstrip(b"\0").split(b"\0")
    require(len(argv) == 4 and argv[1:3] == [b"__session-broker", b"--spec"], "unexpected adopted CLI role")
    values = (proc / "environ").read_bytes().split(b"\0")
    require(all(os.fsencode(key + "=" + env[key]) in values for key in ("WENDY_CONFIG_DIR", "GOCOVERDIR")),
            "adopted operator outside private profile or native interval")
    native = Path(env["GOCOVERDIR"])
    starts = list(native.glob(f"invocation.{pid}.*"))
    require(len(starts) == 1 and starts[0].name.split(".")[-1].isdigit(), "ambiguous operator invocation")
    def identity(path):
        info = path.stat()
        return [info.st_dev, info.st_ino]
    return {"pid": pid, "startTicks": int(fields[19]), "parentPID": os.getpid(),
            "executable": identity(proc / "exe"), "profileDirectory": identity(Path(env["WENDY_CONFIG_DIR"])),
            "nativeDirectory": identity(native), "invocation": starts[0].name}


def reap_operator(birth, native, deadline):
    pid = birth["pid"]
    while True:
        waited, status = os.waitpid(pid, os.WNOHANG)
        if waited == pid:
            break
        if time.monotonic() >= deadline:
            raise TimeoutError("operator process exit")
        time.sleep(0.05)
    require(os.WIFEXITED(status) and os.WEXITSTATUS(status) == 0, "operator exited unsuccessfully")
    # Go finishes its native writes before process exit. Follow the collector's
    # PID/timestamp convention, then leave full validation to the normal journal.
    started = int(birth["invocation"].split(".")[2])
    for counter in native.glob(f"covcounters.*.{pid}.*"):
        parts = counter.name.split(".")
        if (len(parts) == 4 and parts[3].isdigit() and int(parts[3]) >= started
                and counter.stat().st_size and (native / ("covmeta." + parts[1])).is_file()):
            return {**birth, "exit": 0, "counter": counter.name}
    raise ValueError("operator exited without matching native counters")


class Journey:
    def __init__(self, path, artifacts):
        spec = json.loads(path.read_bytes())
        self.generation = str(uuid.UUID(spec["generation"]))
        self.a, self.b = (spec["principals"][role] for role in ("A", "B"))
        for principal in (self.a, self.b):
            match = re.fullmatch(r"spiffe://wendy\.sh/tenant/([0-9a-f-]{36})/device/([0-9a-f-]{36})", principal)
            require(match and all(str(uuid.UUID(s)) == s for s in match.groups()), "invalid issued principal")
        self.tenant = self.a.split("/")[-3]
        require(self.a != self.b and self.b.split("/")[-3] == self.tenant, "two distinct same-tenant peers required")
        self.env = os.environ.copy()
        for key in ("WENDY_DEVICE", "WENDY_AGENT_SOCKET", "WENDY_AUTH_TOKEN", "WENDY_API_KEY"):
            self.env.pop(key, None)
        self.env.update(HOME=spec["operatorHome"], WENDY_CONFIG_DIR=spec["operatorConfigDir"],
                        WENDY_SECRET_STORE="file", WENDY_ANALYTICS="false", WENDY_NO_UPDATE_CHECK="1",
                        WENDY_RUN_NO_CLOUD_FALLBACK="1", CI="1")
        require(Path(spec["operatorHome"]).is_absolute() and Path(spec["operatorConfigDir"]).is_absolute(), "operator paths")
        self.cli = shutil.which("wendy")
        require(self.cli and Path(self.env["GOCOVERDIR"]).is_dir(), "native CLI interval missing")
        self.project = Path(spec["project"])
        app = json.loads((self.project/"wendy.json").read_bytes())
        compose = json.loads((self.project/"compose.yml").read_bytes())
        image = spec["publisherImage"]
        require(app == json.loads((Path(__file__).resolve().parents[3] / "Examples/MeshMDNS/publisher/wendy.json").read_bytes())
                and compose == {"services": {"publisher": {"image": image}}}
                and re.fullmatch(r"[^\s]+@sha256:[0-9a-f]{64}", image), "publisher project binding")
        self.observer = [sys.executable, "-IB", spec["taskObserver"], spec["guestDirectory"], self.generation]
        self.publisher_boot = spec["measuredBoots"]["B"]
        require(uuid.UUID(self.publisher_boot).int and self.publisher_boot != spec["measuredBoots"]["A"], "distinct peer boots")
        self.artifacts = artifacts
        self.failures = Path(spec["privateFailures"])
        owned = self.failures.lstat()
        require(stat.S_ISDIR(owned.st_mode) and owned.st_uid == os.getuid()
                and stat.S_IMODE(owned.st_mode) == 0o700 and not self.failures.is_relative_to(artifacts),
                "private failure output directory required")
        self.events = (artifacts/"mesh-commands.jsonl").open("x")
        self.cleanup_errors = []
        self.operators = {}

    def evidence(self, name, value):
        with (self.artifacts / (name + ".json")).open("x") as f:
            json.dump(value, f, sort_keys=True)

    def task(self, op):
        return json.loads(subprocess.check_output([*self.observer, op], timeout=50))

    def record(self, args, status):
        self.events.write(json.dumps({"argv": args, "status": status})+"\n")
        self.events.flush()

    def call(self, *args, device=None, raw=False):
        argv = ([] if raw else ["--json"]) + (["--device",device] if device else []) + list(args)
        result = subprocess.run([self.cli,*argv],env=self.env,stdin=subprocess.DEVNULL,
                                capture_output=True,text=True,timeout=90)
        self.record(argv,result.returncode)
        if result.returncode:
            with (self.failures / (uuid.uuid4().hex + ".json")).open("x") as f:
                json.dump({"argv": argv, "exit": result.returncode, "stdout": result.stdout, "stderr": result.stderr}, f)
        require(result.returncode == 0, f"CLI exited {result.returncode}: {args[0:2]}")
        return result.stdout if raw or not result.stdout.strip() else json.loads(result.stdout)

    def both_routes(self, sel, phase):
        snapshots = {}
        for src, dst in ((self.a, self.b), (self.b, self.a)):
            view = self.call("net", "topology", device=sel[src])
            if not direct_route(view, src, dst):
                return False
            snapshots[src] = {key: view[key] for key in ("selfPrincipal", "capturedAtUnixMs", "peers", "routes")}
        self.evidence("routes-" + phase, snapshots)
        return True

    def info(self, selector):
        row = self.call("device","info",device=selector)
        require(row["organization"]["id"] == self.tenant and row["version"], "peer management read")
        return row["version"], row["deviceType"], row["organization"]["id"]

    def cleanup(self, label, action):
        try:
            action()
        except Exception as error:
            self.cleanup_errors.append({"phase": label, "error": type(error).__name__})

    def observe_operators(self):
        for pid in adopted_children():
            if pid not in self.operators:
                birth = operator_birth(pid, self.cli, self.env)
                self.operators[pid] = birth
                self.evidence(f"operator-start-{pid}", birth)

    def drain_operators(self):
        deadline = time.monotonic() + 10
        for pid, birth in self.operators.items():
            self.cleanup(f"operator exit {pid}", lambda: self.evidence(
                f"operator-exit-{pid}", reap_operator(birth, Path(self.env["GOCOVERDIR"]), deadline)))
        require(not adopted_children(), "unreaped scenario child")

    @contextlib.contextmanager
    def forward(self, service):
        args=["--device",service["selector"],"net","forward",f"{PORT}:{service['port']}"]
        proc = subprocess.Popen([self.cli,*args],env=self.env,stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,
                                stderr=subprocess.DEVNULL, text=True)
        try:
            with selectors.DefaultSelector() as watch:
                watch.register(proc.stdout,selectors.EVENT_READ)
                require(watch.select(15), "forward listener deadline")
                require(proc.stdout.readline().startswith(f"Forwarding 127.0.0.1:{PORT} to running app port 18080 "),
                        "forward did not bind owned loopback port")
            yield proc
        finally:
            failed = sys.exc_info()[0] is not None
            before = len(self.cleanup_errors)
            def stop():
                if proc.poll() is None:
                    proc.send_signal(signal.SIGINT)
                try:
                    code = proc.wait(timeout=8)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    self.record(args, proc.wait(timeout=5))
                    raise
                self.record(args, code)
                require(code in (0,-signal.SIGINT,130),"unexpected forward exit")

            def check_port():
                with socket.socket() as test:
                    test.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
                    test.bind(("127.0.0.1",PORT))

            self.cleanup("forward exit", stop)
            self.cleanup("forward stdout", proc.stdout.close)
            self.cleanup("forward port closure", check_port)
            if not failed and len(self.cleanup_errors) > before:
                raise RuntimeError("forward cleanup failed: " + repr(self.cleanup_errors[before:]))

    def exercise(self):
        clean=[]
        own_detached_children()
        try:
            # Snapshot before disconnect including on partial connect. waitpid
            # retains an adopted child's PID exclusively until this driver reaps it.
            clean.extend([("operator drain", self.drain_operators),
                          ("operator disconnect", lambda: self.call("net","disconnect",raw=True)),
                          ("operator ownership", self.observe_operators)])
            connection = self.call("net","connect")
            self.observe_operators()
            require(self.operators, "missing owned background operator")
            require(connection["transport"] == "operator-attachment", "operator attachment")
            sel=eventually(lambda: selected_devices(self.call("discover","--type","mesh","--timeout","3s"),
                                                     (self.a,self.b)),60,"discover both issued peers")
            eventually(lambda: self.both_routes(sel, "before"),60,"reciprocal authenticated Ethernet routes")
            self.evidence("discovered", sel)
            before=self.info(sel[self.a])
            def inventory():
                return self.call("device","apps","list",device=sel[self.b])
            require(all(r["name"]!=APP for r in inventory()),"existing publisher")
            def remove():
                if any(r["name"]==APP for r in inventory()):
                    self.call("device","apps","remove",APP,"--force",device=sel[self.b],raw=True)
                require(all(r["name"]!=APP for r in inventory()),"owned publisher remains")
            clean.append(("publisher removal", remove))
            self.call("run","--prefix",str(self.project),"--detach","--no-restart","--skip-cloud-registration",
                      device=sel[self.b],raw=True)
            def catalogue():
                view = self.call("net","services","--type","_http._tcp")
                self.last_catalogue = view
                return service_rows(view,self.b,sel[self.b])
            services=eventually(catalogue,90,"published service")
            require(len(services)==1,"ambiguous publisher")
            s,=services
            require(s["port"]==18080 and s["service"] and s["expiresAtUnixMs"]>time.time()*1000, "inactive publication")
            self.evidence("published", self.last_catalogue)
            task = self.task("task")
            require(task["app"] == APP and task["role"] == "B" and task["bootId"] == self.publisher_boot
                    and task["pid"] > 1 and task["startTicks"] > 0 and task["netns"] > 0, "publisher task")
            self.evidence("publisher-task", task)
            def logs():
                return self.call("device","logs","--app",APP,"--service","publisher","--tail","20","--no-follow",device=sel[self.b],raw=True)
            advertisement = logs()
            expected=response_oracle(s["instance"],advertisement)
            path="/"+uuid.uuid4().hex
            with self.forward(s) as proc:
                received=fetch(path)
                require(received==expected,"forwarded bytes differ from the publisher's exact response")
                request = "GET " + path + " HTTP/1.1"
                eventually(lambda: request in logs(),15,"publisher did not see forwarded request")
                self.evidence("transfer", dict(forwardPID=proc.pid, request=request, status=200, received=received.decode(),
                                              expected=expected.decode(), advertisement=re.search(
                                                  r"Advertising Workshop API [0-9a-f]{8}\._http\._tcp\.local\. at [0-9.]+:8080",
                                                  advertisement).group()))
                self.call("device","apps","stop",APP,device=sel[self.b],raw=True)
                eventually(lambda:any(r["name"]==APP and r.get("runningState")=="STOPPED" for r in inventory()),
                           30,"publisher task still running")
                eventually(lambda:catalogue()==[],min(120,max(10,s["expiresAtUnixMs"]/1000-time.time()+10)),
                           "service withdrawal")
                self.evidence("withdrawn", self.last_catalogue)
                stopped = self.task("stopped")
                require(stopped == {"stopped": task, "tasks": []}, "original publisher still running")
                self.evidence("publisher-stopped", stopped)
                require(proc.poll() is None,"forward process exited before withdrawal check")
                try:
                    fetch("/"+uuid.uuid4().hex)
                except (http.client.RemoteDisconnected, ConnectionResetError, BrokenPipeError) as error:
                    self.evidence("withdrawn-request", dict(forwardPID=proc.pid, result=type(error).__name__))
                else:
                    raise ValueError("stopped publisher returned HTTP")
                require(proc.poll() is None and self.info(sel[self.a])==before and self.both_routes(sel, "after"),
                        "independent peer or Ethernet route lost")
            return dict(publisher=self.b,survivingPeer=self.a,publishedPort=s["port"],publisherBytes=len(expected),
                        forwardSHA256=hashlib.sha256(received).hexdigest(),publisherSHA256=hashlib.sha256(expected).hexdigest(),
                        requestObserved=True,withdrawn=True,peerStillRouted=True)
        finally:
            failed=sys.exc_info()[0] is not None
            for label, action in reversed(clean):
                self.cleanup(label, action)
            self.evidence("cleanup", {"errors": self.cleanup_errors})
            self.events.close()
            if self.cleanup_errors and not failed:
                raise RuntimeError("mesh-owned cleanup failed: "+repr(self.cleanup_errors))

if __name__=="__main__":
    require(sys.platform.startswith("linux") and os.environ.get("WENDY_E2E_ISSUED_MESH")=="true","issued mesh gate")
    print(json.dumps(Journey(Path(sys.argv[1]),Path(sys.argv[2])).exercise(),sort_keys=True))
