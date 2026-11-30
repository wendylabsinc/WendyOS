"""Bounded PTY with a current-screen oracle for the managed dashboard journey."""
from contextlib import contextmanager
import fcntl
import os
from pathlib import Path
import pty
import select
import signal
import struct
import sys
import termios
import time

import pyte

from owned_process import owned_process


class Terminal:
    def __init__(self, master, slave, columns, rows):
        self.master, self.slave = master, slave
        self.screen = pyte.Screen(columns, rows)
        self.screen.write_process_input = lambda value: self.send(value.encode())
        self.stream = pyte.ByteStream(self.screen)
        self.proc = None
        self.resize(columns, rows)
        self.original = termios.tcgetattr(slave)
        self.deadline = time.monotonic() + 75
        self.output = bytearray()
        self.forbidden = ()
        self.check = lambda lines: None

    def resize(self, columns, rows):
        self.screen.resize(lines=rows, columns=columns)
        fcntl.ioctl(self.slave, termios.TIOCSWINSZ, struct.pack("HHHH", rows, columns, 0, 0))
        if self.proc is not None:
            # The CLI has its own session, separate from the PTY owner. Deliver
            # the resize notification to that group after updating kernel size.
            os.killpg(self.proc.pid, signal.SIGWINCH)

    def send(self, keys):
        os.write(self.master, keys)

    def read(self, deadline):
        if select.select([self.master], [], [], max(0, min(0.15, deadline - time.monotonic())))[0]:
            data = os.read(self.master, 65536)
            start = len(self.output)
            self.output.extend(data)
            # A later redraw in this read can already have erased an offending log.
            for token in self.forbidden:
                if self.output.find(token, max(0, start - len(token))) >= 0:
                    raise ValueError(f"peer log token in dashboard output: {token!r}")
            if len(self.output) > 2 * 1024 * 1024:
                raise ValueError("PTY exceeded 2 MiB")
            self.stream.feed(data)
            self.check(self.screen.display)

    def until(self, description, predicate, seconds=8):
        deadline = min(self.deadline, time.monotonic() + seconds)
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                self.read(time.monotonic())
                raise RuntimeError(f"CLI exited {self.proc.returncode} waiting for {description}")
            result = predicate(self.screen.display)
            if result:
                return result
            self.read(deadline)
        raise TimeoutError(f"waiting for {description}")

    def quit(self):
        if termios.tcgetattr(self.slave)[3] & termios.ICANON:
            raise RuntimeError("CLI never entered interactive terminal mode")
        self.send(b"q")
        deadline = min(self.deadline, time.monotonic() + 5)
        while self.proc.poll() is None and time.monotonic() < deadline:
            self.read(deadline)
        restored = termios.tcgetattr(self.slave)
        if sys.platform == "darwin":
            # Darwin marks pending input for retyping on the raw-to-canonical
            # transition. PENDIN is kernel state, independent of the CLI modes.
            restored[3] = (restored[3] & ~termios.PENDIN) | (self.original[3] & termios.PENDIN)
        if self.proc.poll() != 0 or restored != self.original:
            raise RuntimeError(f"q exit {self.proc.returncode}, termios before {self.original}, after {restored}")
        try:
            os.killpg(self.proc.pid, 0)
        except ProcessLookupError:
            print(f"q restored termios and reaped process group {self.proc.pid}")
            return
        raise RuntimeError("PTY group survived successful CLI exit")


@contextmanager
def terminal(command, env, work):
    master, slave = pty.openpty()
    try:
        term = Terminal(master, slave, columns=360, rows=22)
        with owned_process(command, Path(work) / "pty.log", terminal=slave, env=env) as term.proc:
            try:
                yield term
                term.quit()
            except BaseException:
                print("Final PTY bytes:", repr(bytes(term.output[-4096:])), file=sys.stderr)
                print("Last terminal screen:", *[s.rstrip() for s in term.screen.display],
                      sep="\n", file=sys.stderr)
                raise
    finally:
        os.close(slave)
        os.close(master)
