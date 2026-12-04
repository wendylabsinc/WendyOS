"""Emit unittest results in the same event shape as go test -json."""
import argparse
import json
import unittest


class Events(unittest.TestResult):
    def __init__(self, package):
        super().__init__()
        self.package = "github.com/wendylabsinc/wendy/" + package[2:]

    def emit(self, action, test=None, output=None):
        event = {"Action": action, "Package": self.package}
        if test is not None:
            event["Test"] = test.id()
        if output:
            event["Output"] = output
        print(json.dumps(event), flush=True)

    def addSuccess(self, test):
        super().addSuccess(test)
        self.emit("pass", test)

    def addError(self, test, err):
        super().addError(test, err)
        self.emit("fail", test, self._exc_info_to_string(err, test))

    def addFailure(self, test, err):
        super().addFailure(test, err)
        self.emit("fail", test, self._exc_info_to_string(err, test))

    def addSkip(self, test, reason):
        super().addSkip(test, reason)
        self.emit("skip", test, reason)

    def addSubTest(self, test, subtest, err):
        super().addSubTest(test, subtest, err)
        if err:
            self.emit("fail", test, self._exc_info_to_string(err, test))


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--package", required=True)
    parser.add_argument("--repeat", type=int, required=True)
    parser.add_argument("names", nargs="+")
    args = parser.parse_args()
    result = Events(args.package)
    for _ in range(args.repeat):
        unittest.defaultTestLoader.loadTestsFromNames(args.names).run(result)
    success = result.wasSuccessful() and not result.skipped and result.testsRun > 0
    result.emit("pass" if success else "fail")
    return 0 if success else 1


if __name__ == "__main__":
    raise SystemExit(main())
