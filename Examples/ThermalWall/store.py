"""The small file that keeps rules and custom sensor names across restarts.

On a device the directory is a persistent volume (the "persist" entitlement
in wendy.json). The file is rewritten whole and swapped in with a rename, so
a power cut leaves either the old file or the new one.
"""

from __future__ import annotations

import json
import logging
import os
import tempfile

import rules as rules_module

log = logging.getLogger("thermalwall.store")

FILE_NAME = "thermal-wall.json"
FORMAT_VERSION = 1


class Store:
    def __init__(self, directory: str):
        self.directory = directory
        self.path = os.path.join(directory, FILE_NAME)
        # Why the stored file could not be used, for the dashboard; else None.
        self.load_problem = None

    def load(self):
        """Return (rules, names). A missing file is an empty wall.

        A file that cannot be read as this format is moved aside, never
        overwritten in place, and the wall starts empty.
        """
        try:
            with open(self.path, "r", encoding="utf-8") as handle:
                document = json.load(handle)
        except FileNotFoundError:
            return [], {}
        except OSError as exc:
            self.load_problem = f"Stored rules and names could not be read: {exc}"
            log.error(self.load_problem)
            return [], {}
        except ValueError as exc:
            self._set_aside(f"is not valid JSON ({exc})")
            return [], {}
        if not isinstance(document, dict) or document.get("version") != FORMAT_VERSION:
            self._set_aside("is not a version 1 Thermal Wall file")
            return [], {}

        loaded_rules = []
        for entry in document.get("rules") or []:
            try:
                rule_id = entry["id"]
                if not isinstance(rule_id, str) or not rule_id:
                    raise rules_module.ValidationError("id must be a string")
                rule = rules_module.parse_rule({k: v for k, v in entry.items() if k != "id"})
            except (rules_module.ValidationError, KeyError, TypeError, AttributeError) as exc:
                log.warning("dropping a stored rule that is not valid: %s", exc)
                continue
            rule["id"] = rule_id
            loaded_rules.append(rule)

        names = {}
        stored_names = document.get("names")
        if isinstance(stored_names, dict):
            for sensor_id, name in stored_names.items():
                if isinstance(name, str) and name.strip():
                    names[sensor_id] = name
        return loaded_rules, names

    def save(self, rule_list, names) -> None:
        """Write the file; raises OSError when the directory cannot be written."""
        document = {"version": FORMAT_VERSION, "rules": list(rule_list), "names": dict(names)}
        os.makedirs(self.directory, exist_ok=True)
        handle, temporary = tempfile.mkstemp(prefix=FILE_NAME + ".", suffix=".tmp", dir=self.directory)
        try:
            with os.fdopen(handle, "w", encoding="utf-8") as out:
                json.dump(document, out, ensure_ascii=False, indent=2)
                out.write("\n")
                out.flush()
                os.fsync(out.fileno())
            os.replace(temporary, self.path)
        except BaseException:
            try:
                os.unlink(temporary)
            except OSError:
                pass
            raise

    def _set_aside(self, why: str) -> None:
        aside = self.path + ".unreadable"
        try:
            os.replace(self.path, aside)
            self.load_problem = f"The stored rules and names file {why}. It was kept as {aside}; the wall started empty."
        except OSError as exc:
            self.load_problem = f"The stored rules and names file {why} and could not be moved aside: {exc}"
        log.error(self.load_problem)
