#!/usr/bin/env python3
"""Run the tests of this module in parts, and check that the parts cover them.

A package in RACE_PACKAGES, or one whose product code starts a goroutine, runs
all its tests under the race detector. Every other package runs without it,
except its tests that start a goroutine, which run with it.
"""

import argparse
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
HELPER = Path(__file__).resolve().parent / "testparts" / "analyze.go.txt"

# These packages keep the race detector for all tests.
RACE_PACKAGES = ("driver", "driver/vaillant/owner", "driver/replay", "registry")
# Each named part runs one package; the last part runs every other package, so
# a new package is part of it without an edit here.
OWNER = "driver/vaillant/owner"
NAMED_PARTS = {"replay": "driver/replay", "owner": OWNER, "owner-intensive": OWNER}
# These tests account for about half of the owner package's measured CPU time.
OWNER_INTENSIVE_TESTS = (
    "TestDhwModeSessionWritesAndConfirms",
    "TestSetDHWTemperaturePublishesSuccessiveValues",
    "TestSetDHWTemperatureThroughHost",
    "TestSetHoldReadbackDecidesTheOutcome",
    "TestSetHoldStaysOfferedAcrossStatePolls",
    "TestSetZoneModeThroughHost",
    "TestVaillantPublicationGolden",
    "TestZoneSetpointLimitsAskedOncePerStart",
)
REMAINDER = "rest"
PARTS = tuple(NAMED_PARTS) + (REMAINDER,)
# The local gate runs every package at once, so that packages run side by side.
EVERYTHING = "all"
TIMEOUT = "40m"


def go_output(args, root, **kwargs):
    completed = subprocess.run(["go", *args], cwd=root, text=True, capture_output=True, **kwargs)
    if completed.returncode != 0:
        raise RuntimeError("go " + " ".join(args[:3]) + " failed:\n" + completed.stdout[-4000:] + completed.stderr[-4000:])
    return completed.stdout


def module_path(root):
    return go_output(["list", "-m"], root).strip()


def analyze(root):
    """Map each package of the module to what starts goroutines in it."""
    listing = go_output(["list", "-deps", "-test", "-export", "-json", "./..."], root)
    scratch = root / ".tmp"
    scratch.mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="testparts-", dir=scratch) as work:
        helper = Path(work) / "analyze.go"
        shutil.copyfile(HELPER, helper)
        output = go_output(["run", str(helper)], root, input=listing)
    return json.loads(output)


def relative(module, package):
    return "." if package == module else package[len(module) + 1:]


def part_packages(module, analysis, part):
    if part == EVERYTHING:
        return sorted(analysis)
    named = set(NAMED_PARTS.values())
    if part == REMAINDER:
        return sorted(p for p in analysis if relative(module, p) not in named)
    return sorted(p for p in analysis if relative(module, p) == NAMED_PARTS[part])


def pattern(names):
    return "^(" + "|".join(sorted(names)) + ")$"


def invocation(packages, race, run=None, skip=None, bench=None):
    return {"packages": sorted(packages), "race": race, "run": run, "skip": skip, "bench": bench}


def part_invocations(module, analysis, part):
    """The `go test` invocations of one part."""
    all_race, none_race, mixed, benches = [], [], [], []
    for package in part_packages(module, analysis, part):
        found = analysis[package]
        tests = {n: c for n, c in found["tests"].items() if not n.startswith("Benchmark")}
        benchmarks = {n: c for n, c in found["tests"].items() if n.startswith("Benchmark")}
        if relative(module, package) == OWNER and part in ("owner", "owner-intensive"):
            selected = pattern(OWNER_INTENSIVE_TESTS)
            if part == "owner-intensive":
                mixed.append(invocation([package], True, run=selected))
                continue
            mixed.append(invocation([package], True, skip=selected))
            if benchmarks:
                benches.append(invocation([package], True, bench=pattern(benchmarks)))
            continue
        keep = relative(module, package) in RACE_PACKAGES or found["product"]
        concurrent = [n for n, c in tests.items() if c]
        if keep or (tests and len(concurrent) == len(tests)):
            all_race.append(package)
        elif concurrent:
            mixed.append(invocation([package], True, run=pattern(concurrent)))
            mixed.append(invocation([package], False, skip=pattern(concurrent)))
        else:
            none_race.append(package)
        # A benchmark runs one iteration, so that every listed name runs.
        for race in (True, False):
            names = [n for n, c in benchmarks.items() if (keep or c) is race]
            if names:
                benches.append(invocation([package], race, bench=pattern(names)))
    result = []
    if all_race:
        result.append(invocation(all_race, True))
    if none_race:
        result.append(invocation(none_race, False))
    return result + mixed + benches


def plan(module, analysis, parts=PARTS):
    return {part: part_invocations(module, analysis, part) for part in parts}


def command(item):
    args = ["go", "test"]
    if item["race"]:
        args.append("-race")
    args += ["-count=1", "-timeout", TIMEOUT]
    if item["bench"]:
        args += ["-run", "^$", "-bench", item["bench"], "-benchtime", "1x"]
    if item["run"]:
        args += ["-run", item["run"]]
    if item["skip"]:
        args += ["-skip", item["skip"]]
    return args + item["packages"]


def selects(item, package, name):
    if package not in item["packages"]:
        return False
    if name.startswith("Benchmark"):
        return bool(item["bench"] and re.search(item["bench"], name))
    if item["bench"]:
        return False
    if item["run"]:
        return bool(re.search(item["run"], name))
    return not (item["skip"] and re.search(item["skip"], name))


def listed_tests(root):
    """Every (package, name) that `go test -list` prints, and every package."""
    output = go_output(["test", "-list", ".", "-json", "./..."], root)
    names, packages = [], set()
    for line in output.splitlines():
        if not line.startswith("{"):
            continue
        event = json.loads(line)
        package = event.get("Package")
        if not package:
            continue
        packages.add(package)
        text = event.get("Output", "").rstrip("\n")
        if event.get("Action") == "output" and re.fullmatch(r"(Test|Benchmark|Fuzz|Example)\w*", text):
            names.append((package, text))
    return names, packages


def findings(module, analysis, parts, names, packages):
    """Why the parts do not run the listed tests as required; empty if they do."""
    result = []
    invocations = [item for items in parts.values() for item in items]
    planned = {p for item in invocations for p in item["packages"]}
    for package in sorted(packages - planned):
        result.append("package in no part: " + package)
    for package, name in sorted(set(names)):
        chosen = [item for item in invocations if selects(item, package, name)]
        label = package + " " + name
        if len(chosen) != 1:
            result.append("test runs %d times: %s" % (len(chosen), label))
        found = analysis.get(package)
        if found is None or name not in found["tests"]:
            result.append("test unknown to the analysis: " + label)
            continue
        for item in chosen:
            if item["race"]:
                continue
            if relative(module, package) in RACE_PACKAGES:
                result.append("test of a race package without the race detector: " + label)
            elif found["product"]:
                result.append("product starts goroutines, test without the race detector: " + label)
            elif found["tests"][name]:
                result.append("test with a goroutine without the race detector: " + label)
    return result


def run_part(root, module, analysis, part):
    failed = 0
    for item in part_invocations(module, analysis, part):
        args = command(item)
        print("==> " + " ".join(args), flush=True)
        if subprocess.run(args, cwd=root).returncode != 0:
            failed += 1
    return failed


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("check", help="fail unless the parts run every listed test exactly once")
    commands.add_parser("plan", help="print the go test commands of every part")
    run = commands.add_parser("run", help="run one part, or all of them")
    run.add_argument("--part", choices=PARTS + (EVERYTHING,), required=True)
    args = parser.parse_args(argv)
    os.environ.setdefault("GOWORK", "off")
    module = module_path(ROOT)
    analysis = analyze(ROOT)
    if args.command == "plan":
        for part, items in plan(module, analysis).items():
            for item in items:
                print(part + ": " + " ".join(command(item)))
        return 0
    if args.command == "check":
        names, packages = listed_tests(ROOT)
        # Both the hosted parts and the local run must cover every listed test.
        found = []
        for chosen in (PARTS, (EVERYTHING,)):
            found += findings(module, analysis, plan(module, analysis, chosen), names, packages)
        for line in found:
            print(line)
        print("%d listed tests in %d packages, %d findings" % (len(names), len(packages), len(found)))
        return 1 if found or not names else 0
    failed = run_part(ROOT, module, analysis, args.part)
    if failed:
        print("%d go test commands failed" % failed, file=sys.stderr)
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
