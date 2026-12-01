"""Move only case-local, regular Go runtime products to the scenario's native interval."""

import re
import shutil
import sys
from pathlib import Path

source = Path(sys.argv[1])
destination = Path(sys.argv[2]) if sys.argv[2] else None
names = []
for path in source.iterdir():
    if (
        path.is_symlink()
        or not path.is_file()
        or path.stat().st_nlink != 1
        or not re.fullmatch(
            r"(?:covmeta\.[0-9a-f]{32}|covcounters\.[0-9a-f]{32}\.\d+\.\d+|invocation\.\d+\.\d+)",
            path.name,
        )
    ):
        raise ValueError(f"unexpected native output: {path.name}")
    names.append(path.name)
    if destination:
        with path.open("rb") as input_file, (destination / path.name).open("xb") as output_file:
            shutil.copyfileobj(input_file, output_file)
if destination and sys.argv[3] == "0":
    for prefix in ["invocation.1.", "covcounters.", "covmeta."]:
        if not any(n.startswith(prefix) for n in names):
            raise RuntimeError("missing client native output: " + prefix)
