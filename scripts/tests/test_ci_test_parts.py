"""The test parts run every listed test once, and goroutines keep the race detector."""
import contextlib
import copy
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest import mock

REPO = Path(__file__).resolve().parents[2]
SPEC = importlib.util.spec_from_file_location("ci_test_parts", REPO / "scripts/ci_test_parts.py")
parts = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(parts)
SCRATCH = REPO / ".tmp"
SCRATCH.mkdir(exist_ok=True)

MODULE = "example.invalid/parts"

PASSING = 'import "testing"\n\nfunc TestShared(t *testing.T) {}\n'

FILES = {
    "go.mod": "module " + MODULE + "\n\ngo 1.22\n",
    "driver/a_test.go": "package driver\n\n" + PASSING,
    "driver/replay/a_test.go": "package replay\n\n" + PASSING
    + "func TestVaillantPublicationGolden(t *testing.T) {}\n",
    "driver/vaillant/owner/a_test.go": "package owner\n\n" + PASSING
    + "func TestVaillantPublicationGolden(t *testing.T) {}\n"
    + "func TestPrefixTestVaillantPublicationGolden(t *testing.T) {}\n"
    + "func TestVaillantPublicationGoldenSuffix(t *testing.T) {}\n"
    + "func BenchmarkOwner(b *testing.B) {}\n",
    "registry/a_test.go": "package registry\n\n" + PASSING,
    # A dependency whose product code starts goroutines.
    "spawns/a.go": """package spawns

type Bus struct{}

func (b *Bus) Run() { done := make(chan struct{}); go close(done); <-done }

func Start() { new(Bus).Run() }

type Idle struct{}

func (Idle) Run() {}
""",
    "spawns/a_test.go": "package spawns\n\n" + PASSING,
    # Its product code starts a goroutine only through the dependency.
    "caller/a.go": 'package caller\n\nimport "' + MODULE + '/spawns"\n\nfunc Call() { spawns.Start() }\n',
    "caller/a_test.go": "package caller\n\n" + PASSING,
    "untested/a.go": "package untested\n\nfunc Value() int { return 1 }\n",
    "plain/a.go": "package plain\n\nfunc Value() int { return 1 }\n",
    "plain/a_test.go": """package plain

import (
	"context"
	"sync"
	"testing"
	"time"

	"example.invalid/parts/spawns"
)

func TestShared(t *testing.T) {
	var once sync.Once
	once.Do(func() { Value() })
	spawns.Idle{}.Run()
	t.Run("sequential", func(t *testing.T) {})
}

func TestGo(t *testing.T) {
	done := make(chan struct{})
	go close(done)
	<-done
}

func helper() { done := make(chan struct{}); go close(done); <-done }

func TestHelper(t *testing.T) { helper() }

func TestParallelSubtest(t *testing.T) {
	t.Run("one", func(t *testing.T) { t.Parallel() })
}

func TestTimer(t *testing.T) {
	done := make(chan struct{})
	time.AfterFunc(0, func() { close(done) })
	<-done
}

func TestContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer context.AfterFunc(ctx, func() {})()
	cancel()
}

func TestDependency(t *testing.T) { spawns.Start() }

func TestDependencyMethod(t *testing.T) { new(spawns.Bus).Run() }

func TestDependencyValue(t *testing.T) { call := spawns.Start; call() }

var table = []func(){helper}

func TestTable(t *testing.T) { table[0]() }

type double struct{}

func (double) Send() { helper() }

type sender interface{ Send() }

func use(s sender) { s.Send() }

func TestDouble(t *testing.T) { use(double{}) }

func FuzzPlain(f *testing.F) { f.Add(1); f.Fuzz(func(t *testing.T, n int) {}) }

func FuzzGo(f *testing.F) { f.Add(1); f.Fuzz(func(t *testing.T, n int) { helper() }) }

func BenchmarkPlain(b *testing.B) {}
""",
    "plain/x_test.go": """package plain_test

import (
	"fmt"
	"testing"

	"example.invalid/parts/spawns"
)

func TestExternal(t *testing.T) {}

func TestExternalDependency(t *testing.T) { spawns.Start() }

func Example() {
	fmt.Println(1)
	// Output: 1
}
""",
}

CONCURRENT = {
    "TestGo", "TestHelper", "TestParallelSubtest", "TestTimer", "TestContext",
    "TestDependency", "TestDependencyMethod", "TestDependencyValue", "TestTable",
    "FuzzGo", "TestExternalDependency", "TestDouble",
}
PLAIN_ONLY = {"TestShared", "TestExternal", "Example", "FuzzPlain", "BenchmarkPlain"}


class PartsTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.directory = tempfile.TemporaryDirectory(prefix="testparts-", dir=str(SCRATCH))
        cls.addClassCleanup(cls.directory.cleanup)
        cls.root = Path(cls.directory.name)
        for name, text in FILES.items():
            path = cls.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text, encoding="utf-8")
        cls.analysis = parts.analyze(cls.root)
        cls.names, cls.packages = parts.listed_tests(cls.root)
        cls.plan = parts.plan(MODULE, cls.analysis)

    def findings(self, plan=None, analysis=None, names=None, packages=None):
        return parts.findings(
            MODULE, analysis or self.analysis, plan or self.plan,
            names or self.names, packages or self.packages)

    def invocations(self, plan, package, race):
        full = MODULE + "/" + package
        return [item for items in plan.values() for item in items
                if full in item["packages"] and item["race"] is race and not item["bench"]]

    def test_analysis_finds_every_way_a_test_starts_a_goroutine(self):
        found = self.analysis[MODULE + "/plain"]
        self.assertFalse(found["product"])
        self.assertEqual({n for n, c in found["tests"].items() if c}, CONCURRENT)
        self.assertEqual({n for n, c in found["tests"].items() if not c}, PLAIN_ONLY)
        self.assertTrue(self.analysis[MODULE + "/spawns"]["product"])
        self.assertTrue(self.analysis[MODULE + "/caller"]["product"])
        self.assertFalse(self.analysis[MODULE + "/untested"]["product"])

    def test_the_listed_tests_are_covered(self):
        listed = {name for package, name in self.names if package == MODULE + "/plain"}
        self.assertEqual(listed, CONCURRENT | PLAIN_ONLY)
        self.assertIn(MODULE + "/untested", self.packages)
        self.assertEqual(self.findings(), [])
        self.assertEqual(self.findings(plan=parts.plan(MODULE, self.analysis, ("all",))), [])

    def test_the_commands_run_every_test_exactly_once(self):
        ran = {}
        for items in self.plan.values():
            for item in items:
                args = parts.command(item)
                completed = subprocess.run(args[:2] + ["-json", "-v"] + args[2:], cwd=self.root,
                                           text=True, capture_output=True)
                self.assertEqual(completed.returncode, 0, completed.stdout[-3000:] + completed.stderr[-3000:])
                for line in completed.stdout.splitlines():
                    event = json.loads(line) if line.startswith("{") else {}
                    test = event.get("Test", "")
                    text = event.get("Output", "")
                    if test.startswith("Benchmark"):
                        # A benchmark reports no run event in every toolchain.
                        ran.setdefault((event["Package"], test.split("-")[0]), set()).add(len(ran))
                    elif event.get("Action") == "run" and test and "/" not in test:
                        ran.setdefault((event["Package"], test), []).append(item["race"])
                    elif text.startswith("Benchmark"):
                        ran.setdefault((event["Package"], text.split()[0].split("-")[0]), [item["race"]])
        self.assertEqual(set(ran), set(self.names))
        for (package, name), races in ran.items():
            if not name.startswith("Benchmark"):
                self.assertEqual(len(races), 1, package + " " + name)
                if package == MODULE + "/plain":
                    self.assertEqual(races[0], name in CONCURRENT, name)

    def test_the_named_parts_and_the_remainder(self):
        for part, package in parts.NAMED_PARTS.items():
            self.assertEqual(parts.part_packages(MODULE, self.analysis, part), [MODULE + "/" + package])
        rest = set(parts.part_packages(MODULE, self.analysis, "rest"))
        self.assertEqual(rest, set(self.analysis) - {MODULE + "/driver/replay", MODULE + "/driver/vaillant/owner"})
        for package in parts.RACE_PACKAGES:
            self.assertTrue(self.invocations(self.plan, package, True), package)
            self.assertFalse(self.invocations(self.plan, package, False), package)

    def test_owner_parts_select_exact_names_and_keep_race_coverage(self):
        owner = "driver/vaillant/owner"
        for package, name, part in (
            (owner, "TestVaillantPublicationGolden", "owner-intensive"),
            (owner, "TestPrefixTestVaillantPublicationGolden", "owner"),
            (owner, "TestVaillantPublicationGoldenSuffix", "owner"),
            (owner, "TestShared", "owner"),
            (owner, "BenchmarkOwner", "owner"),
            ("driver/replay", "TestVaillantPublicationGolden", "replay"),
        ):
            with self.subTest(package=package, name=name):
                selected = [(key, item["race"]) for key, items in self.plan.items()
                            for item in items if parts.selects(item, MODULE + "/" + package, name)]
                self.assertEqual(selected, [(part, True)])

    def test_a_package_left_out_fails(self):
        for package in sorted(self.packages):
            with self.subTest(package=package):
                plan = copy.deepcopy(self.plan)
                for items in plan.values():
                    for item in items:
                        item["packages"] = [p for p in item["packages"] if p != package]
                self.assertIn("package in no part: " + package, self.findings(plan=plan))
        for part in parts.PARTS:
            with self.subTest(part=part):
                self.assertTrue(self.findings(plan={k: v for k, v in self.plan.items() if k != part}))

    def test_a_test_left_out_or_run_twice_fails(self):
        # The identity of a test is its package and its name: TestShared is in
        # several packages, and leaving out one of them is found by package.
        for package, name in self.names:
            with self.subTest(package=package, name=name):
                plan = copy.deepcopy(self.plan)
                for items in plan.values():
                    for item in list(items):
                        if not parts.selects(item, package, name):
                            continue
                        item["packages"] = [p for p in item["packages"] if p != package]
                        others = [n for p, n in self.names if p == package and n != name
                                  and parts.selects(dict(item, packages=[package]), p, n)]
                        if others:
                            kind = "bench" if item["bench"] else "run"
                            items.append(dict(item, packages=[package], skip=None, **{kind: parts.pattern(others)}))
                self.assertIn("test runs 0 times: " + package + " " + name, self.findings(plan=plan))
                twice = copy.deepcopy(self.plan)
                chosen = next(i for items in twice.values() for i in items if parts.selects(i, package, name))
                twice["rest"].append(copy.deepcopy(chosen))
                self.assertIn("test runs 2 times: " + package + " " + name, self.findings(plan=twice))

    def test_a_goroutine_without_the_race_detector_fails(self):
        for name in sorted(CONCURRENT):
            with self.subTest(name=name):
                plan = copy.deepcopy(self.plan)
                chosen = next(i for items in plan.values() for i in items
                              if parts.selects(i, MODULE + "/plain", name))
                chosen["race"] = False
                self.assertIn("test with a goroutine without the race detector: " + MODULE + "/plain " + name,
                              self.findings(plan=plan))

    def test_race_packages_and_product_goroutines_keep_the_race_detector(self):
        reasons = {package: "test of a race package" for package in parts.RACE_PACKAGES}
        reasons.update({"spawns": "product starts goroutines", "caller": "product starts goroutines"})
        for package, reason in reasons.items():
            with self.subTest(package=package):
                plan = copy.deepcopy(self.plan)
                for item in self.invocations(plan, package, True):
                    item["race"] = False
                self.assertTrue(any(line.startswith(reason) for line in self.findings(plan=plan)))

    def test_a_test_unknown_to_the_analysis_fails(self):
        analysis = copy.deepcopy(self.analysis)
        del analysis[MODULE + "/plain"]["tests"]["TestShared"]
        self.assertIn("test unknown to the analysis: " + MODULE + "/plain TestShared",
                      self.findings(analysis=analysis))

    def test_run_reports_a_failed_command(self):
        with tempfile.TemporaryDirectory(prefix="testparts-", dir=str(SCRATCH)) as directory:
            root = Path(directory)
            (root / "go.mod").write_text("module " + MODULE + "\n\ngo 1.22\n")
            (root / "a_test.go").write_text(
                'package parts\n\nimport "testing"\n\nfunc TestFails(t *testing.T) { t.Fail() }\n')
            analysis = parts.analyze(root)
            real = subprocess.run
            quiet = mock.patch.object(parts.subprocess, "run", lambda args, **kwargs: real(
                args, **{"capture_output": True, **kwargs}))
            with quiet, contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(parts.run_part(root, MODULE, analysis, "rest"), 1)


class WorkflowTests(unittest.TestCase):
    def setUp(self):
        text = (REPO / ".github/workflows/ci.yml").read_text(encoding="utf-8")
        self.part_job = text.split("\n  test-part:\n")[1].split("\n  # The required check")[0]
        self.sum_job = text.split("\n  test:\n")[1].split("\n  driver-imports:\n")[0]

    def test_the_workflow_runs_every_part_and_the_check(self):
        self.assertIn("part: [" + ", ".join(parts.PARTS) + "]", self.part_job)
        self.assertIn("run --part ${{ matrix.part }}", self.part_job)
        self.assertIn("if: matrix.part == 'rest'", self.part_job)
        self.assertIn("python3 scripts/ci_test_parts.py check", self.part_job)

    def test_the_required_job_reports_every_part(self):
        self.assertIn("needs: [classify, test-part]", self.sum_job)
        self.assertIn("PARTS_RESULT: ${{ needs.test-part.result }}", self.sum_job)
        self.assertIn('test "$PARTS_RESULT" = success', self.sum_job)
        self.assertNotIn("continue-on-error", self.part_job + self.sum_job)

    def test_the_local_gate_runs_every_test(self):
        text = (REPO / "scripts/ci_local.sh").read_text(encoding="utf-8")
        self.assertIn("python3 scripts/ci_test_parts.py check", text)
        self.assertIn("python3 scripts/ci_test_parts.py run --part all", text)


if __name__ == "__main__":
    unittest.main()
