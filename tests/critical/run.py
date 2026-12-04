#!/usr/bin/env python3
"""Run actual critical cases and reject incomplete or vacuous qualification.

--focus is for local development only. The default is the release-candidate
contract: every reviewed scenario and operation binding must execute and pass.
CI runs it as --shard K/N parts that durations.json balances; --verify proves
the parts' reports are together one complete run, each case passed once.
A watchdog stops a top-level test past its limit (see limit) with a goroutine
dump, fails it and runs the rest.
"""
import argparse
from collections import Counter
import csv
import json
import os
from pathlib import Path
import queue
import re
import signal
import subprocess
import sys
import threading
import time

HERE = Path(__file__).resolve().parent
PACKAGE = "github.com/open-rails/contentkit/tests/critical"
BINARY = HERE / ".bin" / "critical.test"
DURATIONS = HERE / "durations.json"
# A test that needs the worker binaries calls one of these; its shard builds them.
WORKER_HELPERS = re.compile(r"\b(?:stockWorker|workerBinary)\(")
WORKER_BUILD_SECONDS = 120.0
UNMEASURED_SECONDS = 10.0


def check_inventory(ledger):
    with (HERE / "http_matrix.tsv").open() as source:
        rows = list(csv.DictReader(source, delimiter="\t"))
    planned = {(row["method"].lower(), row["path"]) for row in rows}
    api = json.loads((HERE.parents[1] / "api" / "openapi.json").read_text())
    declared = {(method, path) for path, operations in api["paths"].items() for method in operations}
    if planned != declared:
        raise ValueError(f"HTTP inventory drift: unplanned={declared - planned}, retired={planned - declared}")
    expected = {row["id"]: (row["method"], row["path"]) for row in rows}
    actual = {row["id"]: (row["method"], row["path"]) for row in ledger.get("operation_contracts", [])}
    if actual != expected or len(actual) != len(ledger.get("operation_contracts", [])):
        raise ValueError("HTTP ledger omits, duplicates or changes a selected operation")
    with (HERE / "binding_matrix.tsv").open() as source:
        bindings = list(csv.DictReader(source, delimiter="\t"))
    expected_bindings = {row["id"]: row["name"] for row in bindings}
    if len(expected_bindings) != len(bindings):
        raise ValueError("binding inventory duplicates a selected contract")
    actual_bindings = {row["id"]: row["name"] for row in ledger.get("binding_contracts", [])}
    if actual_bindings != expected_bindings or len(actual_bindings) != len(ledger.get("binding_contracts", [])):
        raise ValueError("binding ledger omits, duplicates or changes a selected contract")


def qualified_cases(ledger, suite="all"):
    check_inventory(ledger)
    if suite == "sdk":
        with (HERE / "binding_matrix.tsv").open() as source:
            selected = {row["id"] for row in csv.DictReader(source, delimiter="\t") if row["language"] == "ts"}
        bindings = [row for row in ledger.get("binding_contracts", []) if row["id"] in selected]
        if not selected or len(bindings) != len(selected):
            raise ValueError("reviewed SDK selection is empty or incomplete")
        expected = set()
        for row in bindings:
            if row.get("status") != "verified" or not row.get("cases") or not row.get("evidence"):
                raise ValueError(f"unqualified public TypeScript binding: {row.get('id')}")
            expected.update(row["cases"])
        return expected
    pending = [row["id"] for row in ledger["required"] if row["status"] != "verified"]
    if pending:
        raise ValueError("critical behavior review is incomplete: " + ", ".join(pending))
    expected = set()
    for row in ledger["required"]:
        cases = row.get("cases", [])
        if not cases or not row.get("evidence"):
            raise ValueError(f"{row['id']} lacks reviewed executable cases/evidence")
        expected.update(cases)
    operations = ledger.get("operation_contracts", [])
    if not operations:
        raise ValueError("selected public operation contracts have not been reviewed")
    for row in operations:
        if row.get("status") != "verified" or not row.get("cases"):
            raise ValueError(f"unqualified public operation contract: {row.get('id')}")
        expected.update(row["cases"])
    bindings = ledger.get("binding_contracts", [])
    if not bindings:
        raise ValueError("selected public Go and TypeScript bindings have not been reviewed")
    for row in bindings:
        if row.get("status") != "verified" or not row.get("cases") or not row.get("evidence"):
            raise ValueError(f"unqualified public binding: {row.get('id')}")
        expected.update(row["cases"])
    return expected


def verify(events, expected):
    started, passed, packages = set(), set(), set()
    runs, passes = Counter(), Counter()
    for event in events:
        action, name = event.get("Action"), event.get("Test")
        if action == "skip":
            raise ValueError(f"selected execution skipped: {name or event.get('Package')}")
        if action in ("fail", "build-fail"):
            raise ValueError(f"selected execution failed: {name or event.get('Package')}")
        if action == "run" and name:
            started.add(name)
            runs[name] += 1
        if action == "pass":
            if name:
                passed.add(name)
                passes[name] += 1
            else:
                packages.add(event.get("Package"))
    if not started or not packages:
        raise ValueError("zero executed tests or no completed test package")
    unfinished = started - passed
    if unfinished:
        raise ValueError("tests did not finish successfully: " + ", ".join(sorted(unfinished)))
    missing = expected - passed
    if missing:
        raise ValueError("selected cases did not execute: " + ", ".join(sorted(missing)))
    repeated = [name for name in expected if runs[name] != 1 or passes[name] != 1]
    if repeated:
        raise ValueError("required cases must each run and pass exactly once: " + ", ".join(sorted(repeated)))
    return len(passed)


def source_tests():
    """Top-level tests, and those that need the worker binaries, from source."""
    tests, workers = set(), set()
    declaration = re.compile(r"^func (Test(?:[^a-z\W]\w*)?)\(\w+ \*testing\.T\) {", re.M)
    for path in sorted(HERE.glob("*_test.go")):
        text = path.read_text()
        # Each top-level function runs to the next one.
        bodies = re.split(r"^(?=func )", text, flags=re.M)
        for body in bodies:
            match = declaration.match(body)
            if not match:
                continue
            if match.group(1) in tests:
                raise ValueError(f"duplicate test {match.group(1)}")
            tests.add(match.group(1))
            if WORKER_HELPERS.search(body):
                workers.add(match.group(1))
    if not tests:
        raise ValueError("no critical tests found")
    return tests, workers


def read_durations():
    if not DURATIONS.exists():
        return {}
    return json.loads(DURATIONS.read_text())["seconds"]


def limit(seconds, test):
    """How long a top-level test may run: three times its measured seconds,
    at least two minutes; ten minutes unmeasured."""
    if test not in seconds:
        return 600.0
    return max(3 * seconds[test], 120.0)


def balance(tests, workers, seconds, count):
    """Longest first onto the least loaded shard. The tests that need the
    worker binaries go together, so one shard builds them."""
    weight = lambda test: seconds.get(test, UNMEASURED_SECONDS)
    units = [[test] for test in sorted(tests - workers)]
    if workers & tests:
        units.append(sorted(workers & tests))
    cost = lambda unit: sum(weight(test) for test in unit) + (WORKER_BUILD_SECONDS if set(unit) & workers else 0)
    # Name order breaks ties, so every shard computes the same plan.
    units.sort(key=lambda unit: (-cost(unit), unit[0]))
    loads, shards = [0.0] * count, [[] for _ in range(count)]
    for unit in units:
        least = min(range(count), key=lambda i: (loads[i], i))
        loads[least] += cost(unit)
        shards[least].extend(unit)
    return [sorted(shard) for shard in shards], loads


def parse_shard(value):
    match = re.fullmatch(r"([1-9][0-9]*)/([1-9][0-9]*)", value or "")
    if not match or int(match.group(1)) > int(match.group(2)):
        raise ValueError("--shard is K/N with 1 <= K <= N")
    return int(match.group(1)), int(match.group(2))


def plan(suite, expected, count):
    """The suite's top-level tests in count shards, and which need workers."""
    tests, workers = source_tests()
    if suite == "sdk":
        tests = {case.split("/", 1)[0] for case in expected}
    missing = {case.split("/", 1)[0] for case in expected} - tests
    if missing:
        raise ValueError("reviewed cases name no test in source: " + ", ".join(sorted(missing)))
    shards, loads = balance(tests, workers, read_durations(), count)
    return shards, loads, workers


def alternation(names):
    return "^(?:" + "|".join(re.escape(name) for name in sorted(names)) + ")$"


def build(binary, race, workers):
    """The test binary, and the worker binaries when asked, built concurrently."""
    env = dict(os.environ, GOWORK="off")
    binary.parent.mkdir(parents=True, exist_ok=True)
    commands = [(HERE, ["go", "test", "-c", "-o", str(binary)] + (["-race"] if race else []) + ["."])]
    if workers:
        commands += [(HERE.parents[1], ["go", "build", "-o", str(HERE / ".bin" / "media-worker"), "./cmd/media-worker"]),
                     (HERE, ["go", "build", "-o", str(HERE / ".bin" / "host-media-worker"), "./testdata/hostworker"])]
    running = [(command, subprocess.Popen(command, cwd=cwd, env=dict(env, CGO_ENABLED="1"))) for cwd, command in commands]
    failed = [" ".join(command) for command, process in running if process.wait()]
    if failed:
        raise ValueError("build failed: " + "; ".join(failed))


def listed(binary):
    """The binary's own top-level tests: the source scan must agree."""
    out = subprocess.run([str(binary), "-test.list", "."], cwd=HERE, capture_output=True, text=True, check=True).stdout
    return {line for line in out.splitlines() if line.startswith("Test")}


class Watch:
    """Runs the test binary into test2json and stops a top-level test past its limit."""

    def __init__(self, binary, report, seconds):
        self.binary, self.report, self.seconds = binary, report, seconds
        self.ended = set()
        self.interrupted = False

    def run(self, selection, deadline):
        while True:
            skip = alternation(self.ended) if self.ended else None
            stopped = self.attempt(selection, skip, max(int(deadline - time.monotonic()), 60))
            if not stopped or self.interrupted or time.monotonic() > deadline:
                return
            print(f"::error title={stopped} stopped::{stopped} ran past its limit; its goroutine dump is in the report; running the rest", flush=True)

    def attempt(self, selection, skip, timeout):
        args = [str(self.binary), "-test.v=test2json", "-test.count=1", f"-test.timeout={timeout}s", "-test.run", selection]
        if skip:
            args += ["-test.skip", skip]
        env = dict(os.environ, GOWORK="off", GOMAXPROCS=os.getenv("GOMAXPROCS", "2"))
        began = time.monotonic()
        # Its own session: the watchdog's signal reaches it and its children only.
        test = subprocess.Popen(args, cwd=HERE, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, start_new_session=True)
        convert = subprocess.Popen(["go", "tool", "test2json", "-t", "-p", PACKAGE], stdin=test.stdout, stdout=subprocess.PIPE, text=True)
        test.stdout.close()
        lines = queue.Queue()
        threading.Thread(target=lambda: ([lines.put(line) for line in convert.stdout], lines.put(None)), daemon=True).start()
        running, stopped, kill_at = {}, None, None
        previous = signal.signal(signal.SIGINT, lambda *_: (setattr(self, "interrupted", True), os.killpg(test.pid, signal.SIGINT)))
        try:
            while True:
                try:
                    line = lines.get(timeout=1)
                except queue.Empty:
                    line = ""
                if line is None:
                    break
                if line:
                    self.emit(line, running)
                if kill_at and time.monotonic() > kill_at:
                    os.killpg(test.pid, signal.SIGKILL)
                    kill_at = None
                if stopped is None:
                    for name, since in sorted(running.items()):
                        ran = time.monotonic() - since
                        if ran > limit(self.seconds, name):
                            stopped, kill_at = name, time.monotonic() + 60
                            print(f"critical: the watchdog stops {name} after {ran:.0f}s, past its limit of {limit(self.seconds, name):.0f}s", flush=True)
                            os.killpg(test.pid, signal.SIGQUIT)
                            break
        finally:
            signal.signal(signal.SIGINT, previous)
        code = test.wait()
        convert.wait()
        try:
            os.killpg(test.pid, signal.SIGKILL)  # whatever the test left running
        except ProcessLookupError:
            pass
        now = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        if stopped:
            why = (f"critical: the watchdog stopped {stopped} past its limit of {limit(self.seconds, stopped):.0f}s "
                   "(three times its seconds in durations.json, at least 2m; 10m unmeasured); its goroutine dump is above\n")
            self.write({"Time": now, "Action": "output", "Package": PACKAGE, "Test": stopped, "Output": why})
            self.write({"Time": now, "Action": "fail", "Package": PACKAGE, "Test": stopped})
            self.ended.add(stopped)
        # test2json reads a passing binary's result from its output; a killed or
        # crashed one leaves none, and go test would report the package failed.
        if code:
            self.write({"Time": now, "Action": "fail", "Package": PACKAGE, "Elapsed": round(time.monotonic() - began, 3)})
        return stopped

    def emit(self, line, running):
        self.report.write(line)
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            return
        name, action = event.get("Test"), event.get("Action")
        if not name or "/" in name:
            return
        if action == "run":
            running[name] = time.monotonic()
        elif action in ("pass", "fail", "skip"):
            running.pop(name, None)
            self.ended.add(name)
            if action != "pass" or os.getenv("CI"):
                print(f"{action.upper():4} {name} ({event.get('Elapsed', 0)}s)", flush=True)

    def write(self, event):
        self.report.write(json.dumps(event) + "\n")


def read_events(path):
    events = []
    for line in path.read_text().splitlines():
        try:
            events.append(json.loads(line))
        except json.JSONDecodeError:
            print(line, file=sys.stderr)
    return events


def top_level(events):
    """Each top-level test's terminal results."""
    results = {}
    for event in events:
        name = event.get("Test")
        if name and "/" not in name and event.get("Action") in ("pass", "fail", "skip"):
            results.setdefault(name, []).append(event["Action"])
    return results


def verify_shards(reports, suite, expected):
    """The shards' reports are together one complete run: each shard ran exactly
    its planned tests, and every selected case passed exactly once."""
    shards = []
    for directory in reports:
        meta = json.loads((directory / "shard.json").read_text())
        shards.append((parse_shard(meta["shard"]), meta, directory))
    count = shards[0][0][1]
    if sorted(index for (index, _), _, _ in shards) != list(range(1, count + 1)) or any(n != count for (_, n), _, _ in shards):
        raise ValueError(f"{len(shards)} shard reports do not make shards 1..{count}: " + ", ".join(meta["shard"] for _, meta, _ in shards))
    planned, _, _ = plan(suite, expected, count)
    events = []
    for (index, _), meta, directory in shards:
        if meta["suite"] != suite or meta["tests"] != planned[index - 1]:
            raise ValueError(f"shard {index}/{count} ran another plan than this checkout makes")
        shard_events = read_events(directory / "go.jsonl")
        ran = set(top_level(shard_events))
        if ran != set(planned[index - 1]):
            raise ValueError(f"shard {index}/{count} ran {sorted(ran - set(planned[index - 1]))} unplanned and missed {sorted(set(planned[index - 1]) - ran)}")
        events += shard_events
    return verify(events, expected), events


def durations(events_list, out):
    """Each top-level test's longest pass in the reports."""
    seconds = {}
    for events in events_list:
        for event in events:
            name = event.get("Test")
            if name and "/" not in name and event.get("Action") == "pass":
                seconds[name] = max(seconds.get(name, 0.0), round(float(event.get("Elapsed", 0.0)), 1))
    out.write_text(json.dumps({
        "meaning": "Seconds each top-level critical test's longest pass took in the complete CI run it was refreshed from. They balance the shards and set "
                   "each test's watchdog limit (three times them, at least 2m). Refresh from a complete run: "
                   "gh run download RUN -n contentkit-critical-durations -D tests/critical",
        "seconds": dict(sorted(seconds.items())),
    }, indent=1) + "\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--focus", help="local top-level Go test expression; never qualification")
    parser.add_argument("--suite", choices=("all", "sdk"), default="all", help="reviewed CI suite; SDK selects all critical TypeScript bindings")
    parser.add_argument("--shard", help="K/N: run shard K of the suite's N durations.json balances; qualifies only with --verify over all N")
    parser.add_argument("--race", action="store_true")
    parser.add_argument("--build", action="store_true", help="only build the test binary (and the worker binaries a --shard needs)")
    parser.add_argument("--binary", type=Path, help="an already built test binary")
    parser.add_argument("--output", type=Path, default=HERE / "results" / "go.jsonl")
    parser.add_argument("--minutes", type=int, default=60, help="the whole execution's limit")
    parser.add_argument("--verify", type=Path, nargs="+", help="saved go -json output, or shard result directories, under the same selection contract")
    parser.add_argument("--durations", type=Path, help="with --verify: write the reports' durations here")
    args = parser.parse_args()
    if args.focus and (os.getenv("CI") or "/" in args.focus):
        raise ValueError("focused execution is local and must select whole top-level tests")
    if args.focus and (args.suite != "all" or args.shard):
        raise ValueError("an ad hoc focus cannot be combined with a reviewed suite or shard")
    ledger = json.loads((HERE / "coverage.json").read_text())
    expected = set() if args.focus else qualified_cases(ledger, args.suite)
    if args.verify:
        if all(path.is_dir() for path in args.verify):
            count, events = verify_shards(args.verify, args.suite, expected)
            scope = f"across {len(args.verify)} shards"
        else:
            events = [event for path in args.verify for event in read_events(path)]
            count, scope = verify(events, expected), str(args.verify[0])
        if args.durations:
            durations([events], args.durations)
        print(f"{'CRITICAL SDK CONTRACT QUALIFIED' if args.suite == 'sdk' else 'CRITICAL CONTRACT QUALIFIED'}: {count} named tests completed; {scope}")
        return
    index, count = parse_shard(args.shard) if args.shard else (1, 1)
    shards, loads, workers = plan(args.suite, expected, count)
    tests = shards[index - 1]
    binary = args.binary.resolve() if args.binary else BINARY
    if args.build or not args.binary:
        needed = {test for test in workers if re.search(args.focus, test)} if args.focus else set(tests) & workers
        build(binary, args.race, needed)
        if args.build:
            return
    if not args.focus:
        built = listed(binary)
        if built != source_tests()[0]:
            raise ValueError(f"the binary's tests and source's differ: {sorted(built ^ source_tests()[0])}")
    # Pure public-value selections need no database. Every integration
    # fixture independently refuses an empty DSN before opening a pool.
    required = [] if args.focus else ["CONTENTKIT_CRITICAL_PG", "CONTENTKIT_CRITICAL_PGBOUNCER"]
    if not args.focus or re.search("Media|Upload|Multipart|Gateway|Browser", args.focus):
        required += ["CONTENTKIT_CRITICAL_S3_ENDPOINT", "CONTENTKIT_CRITICAL_S3_USER", "CONTENTKIT_CRITICAL_S3_PASSWORD"]
    if not args.focus:
        required += ["CONTENTKIT_CRITICAL_CH_ADDR", "CONTENTKIT_CRITICAL_CH_USER", "CONTENTKIT_CRITICAL_CH_PASSWORD",
                     "CONTENTKIT_CRITICAL_CH_TLS_ADDR", "CONTENTKIT_CRITICAL_CH_CA_FILE"]
    missing = [name for name in required if not os.getenv(name)]
    if missing:
        raise ValueError("missing real fixture settings: " + ", ".join(missing))
    selection = args.focus or alternation(tests)
    if args.shard:
        print(f"shard {index}/{count}: {len(tests)} tests, {loads[index - 1]:.0f}s measured", flush=True)
    args.output.parent.mkdir(parents=True, exist_ok=True)
    with args.output.open("w") as report:
        watch = Watch(binary, report, read_durations())
        watch.run(selection, time.monotonic() + args.minutes * 60)
    if args.shard:
        (args.output.parent / "shard.json").write_text(json.dumps({"shard": args.shard, "suite": args.suite, "tests": tests}) + "\n")
    events = read_events(args.output)
    results = top_level(events)
    started = {event["Test"] for event in events if event.get("Action") == "run" and "/" not in event.get("Test", "/")}
    failed = {name for name in started if results.get(name) != ["pass"]}
    if failed or any(event.get("Action") == "fail" for event in events):
        for event in events:
            if event.get("Output") and event.get("Test", "").split("/", 1)[0] in failed | {""}:
                print(event["Output"], end="", file=sys.stderr)
    if watch.interrupted:
        raise ValueError("interrupted")
    if args.focus:
        count = verify(events, expected)
        print(f"LOCAL PARTIAL EXECUTION; NOT QUALIFICATION: {count} named tests completed; {args.output}")
        return
    ran = set(top_level(events))
    if ran != set(tests):
        raise ValueError(f"ran {sorted(ran - set(tests))} unselected and missed {sorted(set(tests) - ran)}")
    count = verify(events, {case for case in expected if case.split("/", 1)[0] in set(tests)})
    if args.shard and count:
        print(f"CRITICAL SHARD {args.shard} PASSED: {count} named tests completed; qualifies only with every shard; {args.output}")
    else:
        print(f"{'CRITICAL SDK CONTRACT QUALIFIED' if args.suite == 'sdk' else 'CRITICAL CONTRACT QUALIFIED'}: {count} named tests completed; {args.output}")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, OSError, subprocess.CalledProcessError) as error:
        sys.exit(f"critical suite refused: {error}")
