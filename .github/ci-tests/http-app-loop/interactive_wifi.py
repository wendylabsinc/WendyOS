"""Drive one real Wi-Fi table without recording raw terminal bytes or secret keystrokes."""
import hashlib
import json
from importlib.metadata import version
import os
from pathlib import Path
import pty
import re
import resource
import subprocess
import sys
import tempfile
import termios
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
from dashboard_terminal import Terminal
from owned_process import owned_process

FIXTURE = Path("/run/wendy-e2e-wifi")


class DiscardTerminalBytes:
    name = "wifi-table"

    def write(self, data):
        return len(data)


def require(condition, label):
    if not condition:
        raise RuntimeError(label)


def validate_fixture():
    require(sys.platform == "linux" and os.geteuid() == 0 and sys.prefix != sys.base_prefix
            and version("pyte") == "0.8.2" and version("wcwidth") == "0.2.13", "unqualified terminal runtime")
    require(FIXTURE.resolve(strict=True) == FIXTURE and FIXTURE.stat().st_uid == 0
            and FIXTURE.stat().st_mode & 0o777 == 0o700, "unqualified fixture directory")
    agent = (Path(os.environ["WENDY_E2E_RUN_DIR"]) / "managed-agent/pid").read_text().strip()
    require(agent.isdecimal() and not os.getenv("WENDY_AGENT_SOCKET"), "unexpected Agent selection")
    net = os.readlink("/proc/self/ns/net")
    require(net == (FIXTURE / "client-netns").read_text().strip() == os.readlink(f"/proc/{agent}/ns/net")
            and net != (FIXTURE / "guest-netns").read_text().strip()
            and os.readlink("/proc/self/ns/mnt") == os.readlink(f"/proc/{agent}/ns/mnt"), "unexpected namespace")
    bus = Path("/run/dbus/system_bus_socket").stat()
    require(f"{bus.st_dev}:{bus.st_ino}" == (FIXTURE / "bus-identity").read_text().strip(), "wrong client bus")
    require({p.name for p in Path("/sys/class/net").iterdir()} == {"lo", "wqclient"}
            and {p.name for p in Path("/sys/class/ieee80211").iterdir()} == {"wq-client"}, "unexpected client radios")
    for family in ("-4", "-6"):
        require(not subprocess.check_output(["ip", family, "route", "show", "default"], timeout=5).strip(), "unexpected default route")
    tag = (FIXTURE / "tag").read_text()
    require(re.fullmatch(r"[a-f0-9]{8}", tag), "invalid private SSID tag")
    return "WQ-" + tag + "-A", "WQ-" + tag + "-B"


def rows(lines, security, *, ranking=False, message=None, allow_cleared=False):
    # Read the columns from the rendered header. Security can be blank even on
    # a real network row, so it cannot identify where the table starts or ends.
    header_pattern = r" (SSID) +(Known) +(Status) +(Security) +(Signal) *"
    headers = [(i, match) for i, line in enumerate(lines) if (match := re.fullmatch(header_pattern, line))]
    if len(headers) != 1:
        return {}
    first, header = headers[0]
    content = [line.rstrip() for line in lines[first + 1:] if line.strip()]
    footers = {"↑/↓ move · enter connect · / filter · r rank · n new · f forget · q quit",
               "type to filter · ↑/↓ move · enter connect · esc cancel"}
    if ranking:
        footers = {"rank mode: ↑/↓ reorder · enter commit · esc cancel"}
    if not content or content.pop() not in footers:
        return {}
    if message is not None:
        if content and content[-1] == message:
            content.pop()
        elif not allow_cleared:
            return {}
    elif content and content[-1] in {f"Connected to {ssid}." for ssid in security}:
        content.pop()
    ssid_col, known_col, status_col, security_col, signal_col = (header.start(i) for i in range(1, 6))
    visible = {}
    for line in content:
        ssid = line[ssid_col:known_col].strip()
        known = line[known_col:status_col].strip()
        status = line[status_col:security_col].strip()
        label = line[security_col:signal_col].strip()
        signal = line[signal_col:].strip()
        if (line[0] not in " >" or ssid not in security or ssid in visible or label != security[ssid]
                or known not in ("", "★") or status not in ("", "Connected")
                or (signal and not re.fullmatch(r"(?:[1-9][0-9]?|100)%", signal))):
            return {}
        visible[ssid] = (status == "Connected", known == "★")
    return visible


def select_filtered(term, ssid, security):
    term.send(b"/")
    term.until("filter editor", lambda lines: any("Filter:" in line for line in lines))
    term.send(ssid.encode("ascii"))
    term.until("one matching Wi-Fi row", lambda lines:
               any("Filter:" in line and ssid in line and "1/2" in line for line in lines)
               and set(rows(lines, security)) == {ssid})
    term.send(b"\r")


def prove_association(kind, ssid, secret):
    # The qualified observer checks the device BSSID, AP authorization, durable profile,
    # lease, route and a fresh interface-bound payload. Never relay free-form diagnostics.
    r = subprocess.run([sys.executable, "-I", str(FIXTURE / "association.py"), kind],
                       capture_output=True, timeout=30)
    require(r.returncode == 0, f"{kind} physical association proof failed")
    require(secret not in r.stdout and hashlib.sha256(secret).hexdigest().encode() not in r.stdout,
            "private material in physical receipt")
    row, = [json.loads(line) for line in r.stdout.splitlines() if line.startswith(b'{"apReceipt":')]
    require(set(row) == {"apReceipt", "ssid", "secure", "bssid", "station", "dhcp", "nonce"}
            and row["ssid"] == ssid and row["secure"] is (kind == "secured"), "wrong physical receipt")
    print(json.dumps(row), flush=True)


def drive(term, secured, peer, secret):
    security = {secured: "WPA2", peer: "Open"}
    term.until("two unconnected unknown networks", lambda lines:
               any("WiFi networks" in s for s in lines) and rows(lines, security) == {s: (False, False) for s in security}, 18)
    select_filtered(term, secured, security)
    term.until("secured password prompt", lambda lines: any(f"Password for {secured}" in s for s in lines))
    require(not termios.tcgetattr(term.slave)[3] & (termios.ECHO | termios.ICANON), "terminal input is not private")
    # Terminal.send logs its argument. Only the terminal master receives these bytes.
    require(os.write(term.master, secret) == len(secret), "incomplete password input")
    term.until("masked password input", lambda lines: any("••••" in s for s in lines))
    term.send(b"\r")
    term.until("secured connected row", lambda lines:
               rows(lines, security) == {secured: (True, True), peer: (False, False)}, 20)
    prove_association("secured", secured, secret)
    select_filtered(term, peer, security)
    term.until("open peer replaced secured association", lambda lines:
               rows(lines, security) == {secured: (False, True), peer: (True, True)}, 20)
    prove_association("open", peer, secret)


def manage_saved(term, secured, peer, secret):
    security = {secured: "WPA2", peer: "Open"}
    saved = {secured: (False, True), peer: (True, True)}

    def profile_check(step):
        result = subprocess.run([sys.executable, "-I", str(FIXTURE / "association.py"), step],
                                capture_output=True, timeout=20)
        require(result.returncode == 0, f"{step} profile verification failed")
        # Emit only checked public UUIDs and priorities, never private files or their hashes.
        proof = json.loads(result.stdout)
        require(set(proof) == {"wifiProfiles", "peer", "secured", "sentinelUUID"}
                and proof["wifiProfiles"] == step, "unexpected profile receipt")
        require(str(uuid.UUID(proof["sentinelUUID"])) == proof["sentinelUUID"], "invalid sentinel UUID")
        for role in ("secured", "peer"):
            profile = proof[role]
            if role == "secured" and step == "rank-forgotten":
                require(profile is None, "forgotten profile still present")
            else:
                require(isinstance(profile, dict) and set(profile) == {"uuid", "priority"}
                        and str(uuid.UUID(profile["uuid"])) == profile["uuid"]
                        and type(profile["priority"]) is int, "invalid saved profile receipt")
        print(json.dumps(proof), flush=True)

    def select_secured(previous_message):
        # A refresh can move the connected peer back to the top. Read the
        # actual cursor and order before navigating to the inactive network.
        def direction(lines):
            visible = rows(lines, security, message=previous_message, allow_cleared=True)
            if visible != saved:
                return None
            if any(line.startswith(">" + secured + " ") for line in lines):
                return "selected"
            if any(line.startswith(">" + peer + " ") for line in lines):
                return "j" if list(visible)[0] == peer else "k"
        key = term.until("saved networks and cursor", direction)
        if key != "selected":
            term.send(key.encode("ascii"))
            term.until("inactive secured row selected", lambda lines: direction(lines) == "selected")

    def ordered(lines, order, **view):
        visible = rows(lines, security, **view)
        return visible == saved and list(visible) == order

    def preview(previous_message=None):
        select_secured(previous_message)
        term.send(b"r")
        term.until("rank mode with current peer first", lambda lines:
                   ordered(lines, [peer, secured], ranking=True))
        term.send(b"k")
        term.until("secured network first in proposed order", lambda lines:
                   ordered(lines, [secured, peer], ranking=True)
                   and any(line.startswith(">" + secured + " ") for line in lines))

    profile_check("rank-baseline")
    preview()
    term.send(b"\x1b")
    canceled = "Cancelled rank edit."
    term.until("canceled order restored", lambda lines:
               ordered(lines, [peer, secured], message=canceled))
    profile_check("rank-canceled")

    preview(canceled)
    # Browsing pins the connected peer first. Commit it as the preferred
    # network so the order remains verifiable even after a fresh scan.
    term.send(b"j")
    term.until("open peer first in proposed order", lambda lines:
               ordered(lines, [peer, secured], ranking=True)
               and any(line.startswith(">" + secured + " ") for line in lines))
    term.send(b"\r")
    committed = "Updated priority for 2 known networks."
    term.until("committed saved-network order", lambda lines:
               ordered(lines, [peer, secured], message=committed))
    profile_check("rank-committed")

    select_secured(committed)
    term.send(b"f")
    term.until("only inactive network forgotten", lambda lines:
               rows(lines, security, message=f"Forgot {secured}.") == {secured: (False, False), peer: (True, True)})
    profile_check("rank-forgotten")
    prove_association("open", peer, secret)


def main():
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    secured, peer = validate_fixture()
    if sys.argv[1:] == ["cleanup"]:
        cleanup(secured, peer)
        return
    require(sys.argv[1:] in ([], ["manage-saved"]), "unexpected Wi-Fi driver arguments")
    secret = (FIXTURE / "passphrase").read_bytes()
    require(re.fullmatch(rb"[0-9a-f]{40}", secret), "invalid fixture passphrase format")
    cmd = ["wendy", "--device", "127.0.0.1:50051", "device", "wifi", "--allow-unverified-device"]
    try:
        run_table(secured, peer, secret, cmd)
    except BaseException as primary:
        try:
            cleanup(secured, peer)
        except Exception as error:
            primary.add_note(f"Wi-Fi cleanup failed: {type(error).__name__}")
        raise
    cleanup(secured, peer)


def cleanup(secured, peer):
    def nmcli(*args):
        result = subprocess.run(["nmcli", "--wait", "10", *args], capture_output=True, timeout=13)
        require(result.returncode == 0, "private NetworkManager cleanup failed")
        return result.stdout.decode("utf-8").splitlines()
    active = nmcli("-g", "GENERAL.CONNECTION", "device", "show", "wqclient")
    if any(name in (secured, peer) for name in active):
        nmcli("device", "disconnect", "wqclient")
    saved = nmcli("-g", "NAME", "connection", "show")
    for ssid in (secured, peer):
        if ssid in saved:
            nmcli("connection", "delete", "id", ssid)
    result = subprocess.run([sys.executable, "-I", str(FIXTURE / "association.py"), "profiles-removed"],
                            capture_output=True, timeout=20)
    require(result.returncode == 0, "private sentinel restoration failed")


def run_table(secured, peer, secret, cmd):
    with tempfile.TemporaryDirectory() as home:
        Path(home, "config.json").write_text('{"completionPromptDismissed":true}')
        env = dict(os.environ, WENDY_CONFIG_DIR=home, WENDY_RUN_NO_CLOUD_FALLBACK="1", TERM="xterm-256color",
                   COLORTERM="truecolor", COLORFGBG="15;0", WENDY_ANALYTICS="false", WENDY_NO_UPDATE_CHECK="1")
        for key in ("CI", "NO_COLOR"):
            env.pop(key, None)
        if sys.argv[1:] == ["manage-saved"]:
            # The plain table marks its selected row with a textual cursor.
            env["NO_COLOR"] = "1"
        master, slave = pty.openpty()
        try:
            term = Terminal(master, slave, columns=120, rows=24, transcript=DiscardTerminalBytes())
            with owned_process(cmd, terminal=slave, env=env) as term.proc:
                drive(term, secured, peer, secret)
                if sys.argv[1:] == ["manage-saved"]:
                    manage_saved(term, secured, peer, secret)
                term.quit(b"q")
                require(secret not in term.output, "terminal exposed the synthetic input")
            print(json.dumps({"wifiTable": "completed", "pid": term.proc.pid, "exit": term.proc.returncode,
                              "termiosRestored": True, "groupDrained": True, "rawTranscriptSaved": False}), flush=True)
        finally:
            os.close(slave)
            os.close(master)


if __name__ == "__main__":
    main()
