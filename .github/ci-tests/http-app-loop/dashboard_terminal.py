"""Bounded PTY with a current-screen oracle for the managed dashboard journey."""
from contextlib import contextmanager
import fcntl
import os
import pty
import select
import signal
import struct
import sys
import termios
import time

import pyte

from owned_process import owned_process


OUTPUT_LIMIT = 2 * 1024 * 1024


class Terminal:
    def __init__(self, master, slave, columns, rows, transcript):
        self.master, self.slave = master, slave
        self.transcript = transcript
        self.screen = pyte.Screen(columns, rows)
        self.screen.write_process_input = lambda value: self.send(value.encode())
        self.stream = pyte.ByteStream(self.screen)
        self.proc = None
        self.output = bytearray()
        self.resize(columns, rows)
        self.original = termios.tcgetattr(slave)
        self.deadline = time.monotonic() + 75
        self.forbidden = ()
        self.check = lambda lines: None

    def phase(self, event):
        print(f"PTY {os.path.basename(self.transcript.name)} byte {len(self.output)}: {event}", flush=True)

    def resize(self, columns, rows):
        self.screen.resize(lines=rows, columns=columns)
        fcntl.ioctl(self.slave, termios.TIOCSWINSZ, struct.pack("HHHH", rows, columns, 0, 0))
        if self.proc is not None:
            # The CLI has its own session, separate from the PTY owner. Deliver
            # the resize notification to that group after updating kernel size.
            os.killpg(self.proc.pid, signal.SIGWINCH)
        self.phase(f"resize {columns}x{rows}")

    def send(self, keys):
        os.write(self.master, keys)
        self.phase(f"send {keys!r}")

    def read(self, deadline, *, wait=True):
        timeout = max(0, min(0.15, deadline - time.monotonic())) if wait else 0
        if not select.select([self.master], [], [], timeout)[0]:
            return False
        data = os.read(self.master, 65536)
        if not data:
            return False
        start = len(self.output)
        remaining = OUTPUT_LIMIT - start
        captured = data[:remaining]
        if self.transcript.write(captured) != len(captured):
            raise OSError("incomplete PTY transcript write")
        self.output.extend(captured)
        if len(data) > remaining:
            raise ValueError("PTY exceeded 2 MiB")
        # A later redraw in this read can already have erased an offending log.
        for token in self.forbidden:
            if self.output.find(token, max(0, start - len(token))) >= 0:
                raise ValueError(f"peer log token in dashboard output: {token!r}")
        self.stream.feed(data)
        self.check(self.screen.display)
        return True

    def drain(self, deadline):
        # The driver keeps the slave open to inspect termios, so EOF alone
        # cannot delimit the tail. After the group exits, drain to quiescence.
        failure = None
        while time.monotonic() < deadline:
            try:
                if not self.read(deadline, wait=False):
                    break
            except ValueError as error:
                if len(self.output) == OUTPUT_LIMIT:
                    raise
                # Save later queued bytes too, even if one frame fails its oracle.
                failure = failure or error
        else:
            raise TimeoutError("deadline draining final PTY bytes")
        if failure is not None:
            raise failure

    def until(self, description, predicate, seconds=8):
        deadline = min(self.deadline, time.monotonic() + seconds)
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                self.drain(deadline)
                raise RuntimeError(f"CLI exited {self.proc.returncode} waiting for {description}")
            result = predicate(self.screen.display)
            if result:
                self.phase(f"observed {description}: {result!r}")
                return result
            self.read(deadline)
        raise TimeoutError(f"waiting for {description}")

    def quit(self, keys):
        action = "q" if keys == b"q" else repr(keys)
        if termios.tcgetattr(self.slave)[3] & termios.ICANON:
            raise RuntimeError("CLI never entered interactive terminal mode")
        self.send(keys)
        deadline = min(self.deadline, time.monotonic() + 5)
        while self.proc.poll() is None and time.monotonic() < deadline:
            self.read(deadline)
        if self.proc.poll() is None:
            raise TimeoutError(f"CLI did not exit after {action}")
        restored = termios.tcgetattr(self.slave)
        if sys.platform == "darwin":
            # Darwin marks pending input for retyping on the raw-to-canonical
            # transition. PENDIN is kernel state, independent of the CLI modes.
            restored[3] = (restored[3] & ~termios.PENDIN) | (self.original[3] & termios.PENDIN)
        if self.proc.poll() != 0 or restored != self.original:
            raise RuntimeError(f"{action} exit {self.proc.returncode}, termios before {self.original}, after {restored}")
        try:
            os.killpg(self.proc.pid, 0)
        except ProcessLookupError:
            self.drain(deadline)
            self.phase(f"{action} restored termios and reaped process group {self.proc.pid}")
            return
        raise RuntimeError("PTY group survived successful CLI exit")


@contextmanager
def terminal(command, env, transcript, *, exit_keys=b"q"):
    master, slave = pty.openpty()
    try:
        with transcript.open("xb", buffering=0) as raw:
            term = Terminal(master, slave, columns=360, rows=22, transcript=raw)
            try:
                with owned_process(command, terminal=slave, env=env) as term.proc:
                    yield term
                    term.quit(exit_keys)
            except BaseException as error:
                term.phase(f"failure: {error}")
                # The assertion already failed. Preserve its cause and capture
                # bytes written during the supervisor's process-group cleanup.
                try:
                    if len(term.output) < OUTPUT_LIMIT:
                        term.drain(time.monotonic() + 1)
                except Exception as tail_error:
                    print(f"Additional PTY cleanup diagnostic: {tail_error}", file=sys.stderr)
                print("Last terminal screen:", *[s.rstrip() for s in term.screen.display],
                      sep="\n", file=sys.stderr)
                raise
            finally:
                print(f"PTY transcript {transcript.name}: {len(term.output)} bytes", flush=True)
    finally:
        os.close(slave)
        os.close(master)
