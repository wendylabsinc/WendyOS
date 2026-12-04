"""Fetches a device's episodes onto this machine with the `wendy` CLI.

An app on a device cannot read episodes; a laptop next to it can. When
THERMAL_WALL_DEVICE is set, a background thread asks the device which
episodes it has and downloads the new ones into the episodes directory,
where the Moments view finds them.

The two commands it runs, and nothing else:

    wendy --json data episodes --device <selector>
    wendy --json data download <episode-id> --output <dir>/<episode-id> \
        --non-interactive --device <selector>

A failure is a sentence in status(), shown in the page; it never stops the
app.
"""

from __future__ import annotations

import json
import logging
import os
import re
import subprocess
import threading
import time

log = logging.getLogger("thermalwall.fetcher")

# Episode ids become directory names, so only plain names are accepted.
EPISODE_ID = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
ANSI = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]")
LIST_TIMEOUT_SECONDS = 60
DOWNLOAD_TIMEOUT_SECONDS = 900
MAX_ATTEMPTS = 3


def run_cli(argv, timeout):
    """Run a command; returns (exit code, stdout, stderr). Raises OSError
    when it cannot be started and subprocess.TimeoutExpired when it hangs."""
    done = subprocess.run(argv, capture_output=True, text=True, timeout=timeout, stdin=subprocess.DEVNULL, check=False)
    return done.returncode, done.stdout, done.stderr


def list_command(cli, device):
    return [cli, "--json", "data", "episodes", "--device", device]


def download_command(cli, device, episode_id, directory):
    return [cli, "--json", "data", "download", episode_id, "--output", os.path.join(directory, episode_id),
            "--non-interactive", "--device", device]  # fmt: skip


def parse_json_line(output):
    """The first line of the output that is a JSON object.

    Over a cloud selector the CLI prints a "Connecting to ... via cloud
    tunnel..." line before its JSON; such lines are skipped.
    """
    for line in output.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            value = json.loads(line)
        except ValueError:
            continue
        if isinstance(value, dict):
            return value
    return None


def last_line(text):
    lines = [ANSI.sub("", line).strip() for line in text.splitlines()]
    lines = [line for line in lines if line]
    return lines[-1][:300] if lines else ""


def _number(value):
    """protojson writes 64-bit integers as strings."""
    try:
        return int(value)
    except (TypeError, ValueError):
        return 0


class EpisodeFetcher:
    def __init__(self, device, directory, runner=run_cli, cli="wendy", interval=20.0, max_bytes=500 * 1024 * 1024, limit=20):
        self.device = device
        self.directory = directory
        self._runner = runner
        self._cli = cli
        self._interval = float(interval)
        self._max_bytes = int(max_bytes)
        self._limit = int(limit)
        self._lock = threading.Lock()
        self._status = {"ok": True, "text": f"Waiting to ask {device} for its episodes.", "checked": None}
        self._failures = {}  # episode id -> attempts
        self._stop = threading.Event()
        self._thread = None

    # ---- status

    def status(self):
        with self._lock:
            return dict(self._status, device=self.device)

    def _say(self, ok, text, checked=False):
        """Set the status line. `checked` marks a finished round, whose time
        the page shows; the log gets a line only when the words change."""
        with self._lock:
            changed = self._status["text"] != text
            self._status = {"ok": ok, "text": text, "checked": time.time() if checked else self._status["checked"]}
        if changed:
            (log.info if ok else log.warning)("%s", text)

    # ---- one round

    def _run(self, argv, timeout):
        """(output object, error sentence). Exactly one of them is None."""
        try:
            code, stdout, stderr = self._runner(argv, timeout)
        except FileNotFoundError:
            return None, f"the wendy CLI was not found (tried to run {argv[0]!r})"
        except subprocess.TimeoutExpired:
            return None, f"the wendy CLI did not answer within {timeout} s"
        except OSError as exc:
            return None, f"the wendy CLI could not be started: {exc}"
        if code != 0:
            return None, last_line(stderr) or last_line(stdout) or f"the wendy CLI exited with status {code}"
        value = parse_json_line(stdout)
        if value is None:
            return None, "the wendy CLI printed no JSON"
        return value, None

    def wanted(self, listing):
        """The episodes worth downloading, newest first: finished ones that
        hold a ROS 2 source, are not here yet and are not too big."""
        skipped_big = 0
        candidates = []
        for episode in listing.get("episodes") or []:
            if not isinstance(episode, dict):
                continue
            episode_id = episode.get("id")
            if not isinstance(episode_id, str) or not EPISODE_ID.match(episode_id):
                continue
            sources = episode.get("sources")
            if isinstance(sources, list) and sources and not any(str(s).startswith("ros2:") for s in sources):
                continue  # no sensor topic in it: nothing for the wall
            if os.path.exists(os.path.join(self.directory, episode_id)):
                continue
            if self._failures.get(episode_id, 0) >= MAX_ATTEMPTS:
                continue
            if _number(episode.get("size_bytes")) > self._max_bytes:
                skipped_big += 1
                continue
            candidates.append((_number(episode.get("started_unix_nanos")), episode_id))
        candidates.sort(reverse=True)
        return [episode_id for _, episode_id in candidates[: self._limit]], skipped_big

    def run_once(self):
        """Ask the device once and download what is new. Returns the ids
        downloaded."""
        listing, error = self._run(list_command(self._cli, self.device), LIST_TIMEOUT_SECONDS)
        if error:
            self._say(False, f"Could not list the episodes of {self.device}: {error}", checked=True)
            return []
        try:
            os.makedirs(self.directory, exist_ok=True)
        except OSError as exc:
            self._say(False, f"Cannot write to {self.directory}: {exc}")
            return []
        wanted, skipped_big = self.wanted(listing)
        downloaded, failed = [], None
        for index, episode_id in enumerate(wanted):
            self._say(True, f"Downloading episode {episode_id} from {self.device} ({index + 1} of {len(wanted)}).")
            _, error = self._run(download_command(self._cli, self.device, episode_id, self.directory), DOWNLOAD_TIMEOUT_SECONDS)
            if error:
                self._failures[episode_id] = self._failures.get(episode_id, 0) + 1
                failed = f"Could not download episode {episode_id}: {error}"
                if self._failures[episode_id] >= MAX_ATTEMPTS:
                    failed += f" Gave up on it after {MAX_ATTEMPTS} attempts."
                continue
            downloaded.append(episode_id)
        if failed:
            self._say(False, failed, checked=True)
        else:
            total = len(listing.get("episodes") or [])
            text = f"In step with {self.device}: it lists {total} finished episode{'' if total == 1 else 's'}"
            if downloaded:
                text += f", {len(downloaded)} downloaded just now"
            if skipped_big:
                text += f", {skipped_big} left out for being larger than {self._max_bytes // (1024 * 1024)} MB"
            self._say(True, text + ".", checked=True)
        return downloaded

    # ---- the thread

    def start(self):
        self._thread = threading.Thread(target=self._loop, name="episode-fetcher", daemon=True)
        self._thread.start()

    def stop(self):
        self._stop.set()

    def _loop(self):
        while not self._stop.is_set():
            try:
                self.run_once()
            except Exception as exc:  # the page must outlive a fetcher bug
                log.exception("episode fetch failed")
                self._say(False, f"Fetching episodes failed: {exc}")
            self._stop.wait(self._interval)
