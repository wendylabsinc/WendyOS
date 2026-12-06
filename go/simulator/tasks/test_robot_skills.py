import json
from pathlib import Path
from unittest.mock import patch

import pytest
import robot_skills


def skill():
    return json.loads(robot_skills.CATALOG.read_text())[0]


def test_wrong_robot_refused_before_any_device_command():
    with patch.object(robot_skills, "wendy_json") as cli:
        with pytest.raises(ValueError, match="requires"):
            robot_skills.verify_target(skill(), "different-robot.local")
        cli.assert_not_called()


def test_unexpected_release_commit_never_assembles(tmp_path):
    with patch.object(robot_skills.subprocess, "run") as run, patch.object(
        robot_skills.subprocess, "check_output", return_value="wrong-commit\n"
    ):
        with pytest.raises(ValueError, match="catalogued commit"):
            robot_skills.assemble(skill(), None, tmp_path)
        assert run.call_count == 1
        assert run.call_args.args[0][:2] == ["git", "-c"]


def test_installer_creates_stopped_container_and_verifies_it(tmp_path):
    selected = skill()
    with patch.object(robot_skills, "check_existing", return_value=False), patch.object(
        robot_skills, "installed_app", return_value={"name": selected["appId"], "version": selected["version"], "runningState": "STOPPED"}
    ), patch.object(robot_skills.subprocess, "run") as run:
        robot_skills.install(selected, selected["hostname"] + ".local", tmp_path)
        command = run.call_args.args[0]
        assert "--deploy" in command
        assert "--no-restart" in command


def test_running_version_requires_manual_stop_before_replace():
    selected = skill()
    with patch.object(robot_skills, "verify_target"), patch.object(robot_skills, "installed_app", return_value={
        "name": selected["appId"], "version": "old", "runningState": "RUNNING"
    }):
        with pytest.raises(ValueError, match="replace a stopped version"):
            robot_skills.check_existing(selected, selected["hostname"] + ".local", "old")
