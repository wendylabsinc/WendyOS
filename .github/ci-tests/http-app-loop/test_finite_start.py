"""Check the actual observer arguments with the repository's containerd event parser."""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import finite_start


# Exercise the same parser and event field adaptors used by Exchange.Subscribe.
PARSER = r'''package main

import (
    "fmt"
    "os"

    api "github.com/containerd/containerd/api/events"
    "github.com/containerd/containerd/v2/core/events"
    "github.com/containerd/containerd/v2/pkg/filters"
    "github.com/containerd/typeurl/v2"
)

func main() {
    args := os.Args[1:]
    invalid := false
    for _, arg := range args {
        if _, err := filters.ParseAll(arg); err != nil {
            fmt.Fprintln(os.Stderr, err)
            invalid = true
        }
    }
    if invalid {
        os.Exit(1)
    }
    filter, err := filters.ParseAll(args...)
    if err != nil {
        panic(err)
    }
    const owned = "e2e-control_web"
    create := &api.ContainerCreate{ID: owned}
    exit := &api.TaskExit{ID: owned, ContainerID: owned, Pid: 42, ExitStatus: 23}
    check := func(ns, topic string, event any, want bool) {
        payload, err := typeurl.MarshalAny(event)
        if err != nil {
            panic(err)
        }
        got := filter.Match(&events.Envelope{Namespace: ns, Topic: topic, Event: payload})
        if got != want {
            panic(fmt.Sprintf("%s %s %+v matched %t, want %t", ns, topic, event, got, want))
        }
    }
    check("default", "/containers/create", create, true)
    check("default", "/tasks/exit", exit, true)
    check("other", "/tasks/exit", exit, false)
    check("default", "/tasks/delete", exit, false)
    check("default", "/containers/create", &api.ContainerCreate{ID: "peer_web"}, false)
    check("default", "/tasks/exit", &api.TaskExit{ID: "exec", ContainerID: owned}, false)
}
'''


class FiniteStartFilterTests(unittest.TestCase):
    def test_subscription_selects_create_and_init_exit_for_owned_app(self):
        repo = Path(__file__).resolve().parents[3]
        app = "e2e-control"
        with tempfile.TemporaryDirectory() as temp:
            # Give observe its own project and stop at the ctr subscription boundary.
            project = Path(temp, app)
            project.mkdir()
            (project / "compose.yml").write_text('{"services":{"web":{}}}')
            with patch.object(finite_start, "Path", side_effect=lambda *parts: Path(temp, *parts)):
                with patch.object(subprocess, "Popen", side_effect=InterruptedError) as launch:
                    with self.assertRaises(InterruptedError):
                        finite_start.observe(app, [])
            argv, = launch.call_args.args
            self.assertEqual(argv[:6], ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default", "events"])
            program = Path(temp, "check.go")
            program.write_text(PARSER)
            subprocess.run(["go", "run", "-mod=readonly", program, *argv[6:]], cwd=repo, check=True,
                           timeout=120, env=dict(os.environ, GOPROXY="off", GOSUMDB="off", GOTOOLCHAIN="local"))


if __name__ == "__main__":
    unittest.main()
