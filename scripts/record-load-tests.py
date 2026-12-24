#!/usr/bin/env python3
"""Runs the tests that once failed on a busy Mac 20 times each, under the race
detector and on two processors, and writes the counts to `load_tests` of
docs/evidence/final-run.json (about fifteen minutes).

Two processors stand in for a busy machine without making this one busy. Bounds
on time are not judged under the race detector (`make gate` and
scripts/record-reentry.sh judge them without it): what is counted here is that
everything the tests wait for comes, and that nothing breaks."""
import concurrent.futures, datetime, json, os, pathlib, re, subprocess, sys, tempfile

RUNS, AT_ONCE = 20, 5  # processes of two processors each
TESTS = {
    "leaseconn": [
        "TestCloseDoesNotWaitForAStalledRoute", "TestStreamOutlivesEveryRoute", "TestLeavingConfirmsTheTerminalMessage",
        "TestOwnerStopIsHeardAfterTheDataEnds", "TestAHeldBackWriterIsLetGo",
    ],
    "lend": ["TestV100MatrixA3VirtualDeviceMutexRaceTable"],
    "screen": ["TestScreenLaneDirectEndToEndAndBarrier"],
    # TestReentry has row 11 of TestMatrix in it, through the same code.
    "cli": [
        "TestReentry", "TestLendOfferOneCommandEveryDeviceKind", "TestLendGUIUnattendedPickerEndToEnd",
        "TestScreenServeIOSUnconfirmedTeardownParksWDACleanupAndUnparkRecovers", "TestLabWrongCallerKey",
        "TestLendOfferHoldsNoCallerDescriptor", "TestScreenServeDetachWithUI", "TestScreenServeDetachHonorsWait",
    ],
    "ios": [
        "TestRegressionS1_1HeldSimctlLaunchStopKillsIndependentRunnerBeforeRevokeReturns",
        "TestPhysicalXcodebuildRunnerStopKillsProcessGroupAndTerminatesPostBarrier",
    ],
}
PARTS = {"TestReentry": 5}  # so many processes share its runs

root = pathlib.Path(__file__).resolve().parent.parent
out = root / "docs/evidence/final-run.json"


def git(*args):
    return subprocess.run(["git", *args], cwd=root, check=True, capture_output=True, text=True).stdout.strip()


def run(job):
    binary, pkg, test, runs = job
    p = subprocess.run(
        [binary, "-test.run", f"^{test}$", "-test.count", str(runs), "-test.parallel", "10", "-test.timeout", "60m", "-test.v"],
        cwd=root / "internal" / pkg, env={**os.environ, "GOMAXPROCS": "2"}, capture_output=True, text=True)
    passed = len(re.findall(rf"^--- PASS: {test} ", p.stdout, re.M))
    # A run that is missing, because the process died, counts as failed.
    if passed != runs or p.returncode != 0:
        print("\n".join(l[:400] for l in p.stdout.splitlines() if re.search(r"_test\.go:\d+: |--- FAIL|^panic|DATA RACE", l)), p.stderr[-2000:], file=sys.stderr)
    return test, runs, max(runs - passed, int(p.returncode != 0))


def source():
    """The commit that the tree is, which it has to be all the time."""
    if git("status", "--porcelain", "--", "cmd", "internal", "go.mod", "go.sum", "third_party"):
        sys.exit("the code is not that of a commit, and the record names one")
    return git("rev-parse", "HEAD")


def main():
    commit, load = source(), round(os.getloadavg()[0], 1)
    with tempfile.TemporaryDirectory() as tmp:
        jobs = []
        for pkg, tests in TESTS.items():
            binary = f"{tmp}/{pkg}.test"
            subprocess.run(["go", "test", "-race", "-c", "-o", binary, f"./internal/{pkg}"], cwd=root, check=True)
            for test in tests:
                parts = PARTS.get(test, 1)
                jobs += [(binary, pkg, test, RUNS // parts)] * parts
        # The long ones first.
        jobs.sort(key=lambda j: j[2] not in PARTS)
        done = {}
        with concurrent.futures.ThreadPoolExecutor(AT_ONCE) as pool:
            for test, runs, failures in pool.map(run, jobs):
                r = done.setdefault(test, {"id": test, "runs": 0, "failures": 0})
                r["runs"] += runs
                r["failures"] += failures
    if source() != commit:
        sys.exit("not written: the tree became another commit meanwhile")
    record = json.loads(out.read_text()) if out.exists() else {}
    record["load"] = {
        "recorded_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "commit": commit, "race": True, "load": [load, round(os.getloadavg()[0], 1)], "gomaxprocs": 2, "times_judged": False,
    }
    record["load_tests"] = sorted(done.values(), key=lambda r: r["id"])
    out.write_text(json.dumps(record, indent=2) + "\n")
    for r in record["load_tests"]:
        print(f'{r["id"]}: {r["failures"]} of {r["runs"]} failed')
    sys.exit(any(r["failures"] for r in record["load_tests"]))


main()
