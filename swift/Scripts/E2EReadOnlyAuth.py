"""Check a dedicated CLI fixture before copying credentials for read-only device specs."""
import argparse
import json
import os
from pathlib import Path


def limited_auth(source):
    # Parse and return the same bytes, so a replacement cannot slip between validation and copy.
    source = Path(source).resolve()
    if source == (Path.home() / ".wendy/config.json").resolve():
        raise ValueError("use a separate device test fixture")
    data = source.read_bytes()

    def check_fields(obj):
        if any(key.casefold() in {"refreshtoken", "registryprivatekey", "registrykeyid"} for key in obj):
            raise ValueError("remove refresh and registry credentials before using the fixture")
        return obj

    document = json.loads(data, object_hook=check_fields)
    accounts = [value for key, value in document.items() if key.casefold() == "auth"]
    if len(accounts) > 1 or (accounts and (not isinstance(accounts[0], list) or len(accounts[0]) > 1)):
        raise ValueError("use a dedicated fixture for at most one Cloud account")
    return data


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source")
    parser.add_argument("destination", nargs="?")
    args = parser.parse_args()
    try:
        data = limited_auth(args.source)
        if args.destination:
            os.umask(0o077)
            target = Path(args.destination)
            target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            target.write_bytes(data)
    except (OSError, ValueError, AttributeError):
        parser.exit(1, "Use a dedicated single-account fixture without refresh or registry credentials.\n")
