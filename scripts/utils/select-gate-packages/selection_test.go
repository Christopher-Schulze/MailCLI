package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func fixturePackage(name string) listedPackage {
	return listedPackage{Dir: "/product/" + name, ImportPath: "example/" + name, Module: &listedModule{Path: "example", Main: true}}
}

func fixtureGraph() []listedPackage {
	leaf := fixturePackage("leaf")
	consumer := fixturePackage("consumer")
	consumer.Imports = []string{leaf.ImportPath}
	testConsumer := fixturePackage("testconsumer")
	testConsumer.TestImports = []string{consumer.ImportPath}
	externalTest := fixturePackage("externaltest")
	externalTest.XTestImports = []string{leaf.ImportPath}
	return []listedPackage{leaf, consumer, testConsumer, externalTest, fixturePackage("unrelated")}
}

func TestSelectionIncludesTransitiveReverseAndTestImports(t *testing.T) {
	cases := []struct {
		name string
		path string
	}{
		{name: "go source", path: "leaf/value.go"},
		{name: "unlisted test source", path: "leaf/value_test.go"},
		{name: "embedded asset", path: "leaf/assets/template.js"},
		{name: "test data", path: "leaf/testdata/input.txt"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			plan, err := selectChecks("/product", fixtureGraph(), fixtureGraph(), []byte(test.path+"\x00"))
			want := []string{"example/consumer", "example/externaltest", "example/leaf", "example/testconsumer"}
			if err != nil || !slices.Equal(plan.Packages, want) {
				t.Fatalf("packages = %v, error = %v; want %v", plan.Packages, err, want)
			}
		})
	}
}

// A listed test file reaches only its own package's test binary; an embedded
// one stays a production input with every reverse dependency.
func TestTestOnlyChangeSelectsOnlyItsPackage(t *testing.T) {
	all := []string{"example/consumer", "example/externaltest", "example/leaf", "example/testconsumer"}
	for _, test := range []struct {
		name    string
		path    string
		prepare func(baseline, staged []listedPackage)
		want    []string
	}{
		{name: "internal test file", path: "leaf/value_test.go", prepare: func(baseline, staged []listedPackage) {
			baseline[0].TestGoFiles, staged[0].TestGoFiles = []string{"value_test.go"}, []string{"value_test.go"}
		}, want: []string{"example/leaf"}},
		{name: "added external test file", path: "leaf/new_test.go", prepare: func(_, staged []listedPackage) {
			staged[0].XTestGoFiles = []string{"new_test.go"}
		}, want: []string{"example/leaf"}},
		{name: "embedded test file", path: "leaf/value_test.go", prepare: func(baseline, staged []listedPackage) {
			baseline[0].TestGoFiles, staged[0].TestGoFiles = []string{"value_test.go"}, []string{"value_test.go"}
			staged[0].TestEmbedFiles = []string{"value_test.go"}
		}, want: all},
		{name: "test file listed by another directory", path: "leaf/value_test.go", prepare: func(_, staged []listedPackage) {
			staged[1].TestGoFiles = []string{"value_test.go"}
		}, want: all},
	} {
		t.Run(test.name, func(t *testing.T) {
			baseline, staged := fixtureGraph(), fixtureGraph()
			test.prepare(baseline, staged)
			plan, err := selectChecks("/product", baseline, staged, []byte(test.path+"\x00"))
			if err != nil || !slices.Equal(plan.Packages, test.want) {
				t.Fatalf("packages = %v, error = %v; want %v", plan.Packages, err, test.want)
			}
		})
	}
}

func TestDeletedPackageRetainsSurvivingDependents(t *testing.T) {
	baseline := fixtureGraph()
	staged := append([]listedPackage{}, baseline[1:]...)
	staged[0].Imports = nil
	staged[2].XTestImports = nil
	plan, err := selectChecks("/product", baseline, staged, []byte("leaf/value.go\x00"))
	want := []string{"example/consumer", "example/externaltest", "example/testconsumer"}
	if err != nil || !slices.Equal(plan.Packages, want) {
		t.Fatalf("deleted package closure = %v, %v", plan.Packages, err)
	}
}

func TestRealTestSuffixPackageIsNotConfusedWithGeneratedTestBinary(t *testing.T) {
	for _, test := range []struct {
		name string
		file string
		want bool
	}{
		{name: "real package", file: "main.go", want: true},
		{name: "generated test binary", file: "/cache/generated-test-main", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			pkg := fixturePackage("leaf.test")
			pkg.Name, pkg.GoFiles = "main", []string{test.file}
			if got := ordinaryPackage(pkg); got != test.want {
				t.Fatalf("ordinary package = %t, want %t", got, test.want)
			}
		})
	}
}

func TestModuleChangeSelectsConsumersWithoutUnrelatedPackages(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		t.Run(map[bool]string{false: "version", true: "replacement"}[replacement], func(t *testing.T) {
			baseline, staged := fixtureGraph(), fixtureGraph()
			before := listedPackage{ImportPath: "dependency/api", Module: &listedModule{Path: "dependency", Version: "v1.0.0"}}
			after := listedPackage{ImportPath: before.ImportPath, Module: &listedModule{Path: "dependency", Version: "v1.1.0"}}
			if replacement {
				after.Module.Version = before.Module.Version
				after.Module.Replace = &listedModule{Path: "dependency", Dir: "/replacement"}
			}
			baseline[0].Imports, staged[0].Imports = []string{before.ImportPath}, []string{before.ImportPath}
			plan, err := selectChecks("/product", append(baseline, before), append(staged, after), []byte("go.mod\x00"))
			want := []string{"example/consumer", "example/externaltest", "example/leaf", "example/testconsumer"}
			if err != nil || !plan.VerifyModules || !slices.Equal(plan.Packages, want) {
				t.Fatalf("module closure = %+v, %v", plan, err)
			}
		})
	}
}

func TestDocumentationAndToolingRoutes(t *testing.T) {
	cases := []struct {
		path  string
		docs  bool
		check string
	}{
		{path: "README.md", docs: true, check: "scripts/tests/test-bootstrap.sh"},
		{path: "cleanup.sh", check: "scripts/tests/test-cleanup.sh"},
		{path: "docs/documentation.md", docs: true},
		{path: "skills/mailcli/SKILL.md", docs: true, check: "scripts/tests/test-skill-drift.sh"},
		{path: ".github/workflows/ci.yml", docs: true, check: "scripts/tests/test-verification-policy.sh"},
		{path: "scripts/utils/manage-write-lease.sh", check: "scripts/tests/test-write-coordination.sh"},
		{path: "scripts/tests/test-bootstrap.sh", check: "scripts/tests/test-bootstrap.sh"},
		{path: ".golangci.yml", check: "scripts/tests/test-verification-policy.sh"},
		{path: "scripts/utils/golangci-lint-version", check: "scripts/tests/test-fast-gate.sh"},
		{path: "scripts/release/verify-install-linux.sh", check: "scripts/tests/test-linux-installer-json.sh"},
		{path: "scripts/build/build.sh", check: "scripts/tests/test-build-output.sh"},
		{path: "scripts/release/check-package-links.sh", check: "scripts/tests/test-release.sh"},
		{path: "scripts/release/pack-release-archive.sh", check: "scripts/tests/test-release.sh"},
		{path: "scripts/tests/report-release-state.sh", check: "scripts/tests/test-release-state.sh"},
		{path: "scripts/tests/report-skill-drift.sh", check: "scripts/tests/test-skill-drift.sh"},
		{path: "scripts/benchmarks/summarize-performance-evidence.sh", check: "scripts/tests/test-benchmark-summary.sh"},
		{path: "scripts/benchmarks/run-performance-evidence.sh", check: "scripts/tests/test-benchmark-summary.sh"},
		{path: "scripts/tests/run-linux-platform-tests.sh", check: "scripts/tests/test-benchmark-summary.sh"},
		{path: "scripts/release/install.sh", check: "scripts/tests/test-install-skill-ownership.sh"},
		{path: "scripts/release/install.sh", check: "scripts/tests/test-install-local.sh"},
		{path: "scripts/release/install-latest.sh", check: "scripts/tests/test-bootstrap.sh"},
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "scripts", "tests"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "tests", "test-bootstrap.sh"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range cases {
		t.Run(test.path, func(t *testing.T) {
			plan, err := selectChecks(root, fixtureGraph(), fixtureGraph(), []byte(test.path+"\x00"))
			if err != nil || plan.Documentation != test.docs || (test.check != "" && !slices.Contains(plan.ShellChecks, test.check)) {
				t.Fatalf("route = %+v, %v", plan, err)
			}
			if len(plan.Packages) != 0 {
				t.Fatalf("non-Go path unexpectedly selected packages: %v", plan.Packages)
			}
		})
	}
}

// A production Go file under internal/ selects the error catalog tests; test
// files, other Go files and documentation do not.
func TestProductionGoChangesSelectTheErrorCatalog(t *testing.T) {
	for _, test := range []struct {
		path string
		want bool
	}{
		{path: "internal/mailapp/client.go", want: true},
		{path: "internal/cli/run.go", want: true},
		{path: "internal/mailapp/client_test.go", want: false},
		{path: "cmd/mailcli/main.go", want: false},
		{path: "docs/documentation.md", want: false},
	} {
		plan, err := selectChecks(t.TempDir(), fixtureGraph(), fixtureGraph(), []byte(test.path+"\x00"))
		if err != nil || plan.ErrorCatalog != test.want {
			t.Fatalf("%s: error catalog selection = %t, %v; want %t", test.path, plan.ErrorCatalog, err, test.want)
		}
	}
}

// A test file under cmd/ or internal/, which the benchmark summary test
// scans for benchmarks, selects that test; other files do not.
func TestProductTestFileChangesSelectTheBenchmarkSummary(t *testing.T) {
	for _, test := range []struct {
		path string
		want bool
	}{
		{path: "internal/mailstore/mirror_scale_linux_test.go", want: true},
		{path: "cmd/mailcli/main_test.go", want: true},
		{path: "internal/mailstore/mirror.go", want: false},
		{path: "scripts/utils/select-gate-packages/selection_test.go", want: false},
		{path: "docs/documentation.md", want: false},
	} {
		plan, err := selectChecks(t.TempDir(), fixtureGraph(), fixtureGraph(), []byte(test.path+"\x00"))
		if got := slices.Contains(plan.ShellChecks, "scripts/tests/test-benchmark-summary.sh"); err != nil || got != test.want {
			t.Fatalf("%s: benchmark summary selection = %t, %v; want %t", test.path, got, err, test.want)
		}
	}
}

// A shell test deleted by the patch leaves the registry with it, so the plan
// never selects it.
func TestDeletedShellTestIsNotSelected(t *testing.T) {
	plan, err := selectChecks(t.TempDir(), fixtureGraph(), fixtureGraph(), []byte("scripts/tests/test-removed.sh\x00"))
	if err != nil || len(plan.ShellChecks) != 0 {
		t.Fatalf("deleted test route = %+v, %v", plan, err)
	}
}

func TestLinterPolicyChangesLintEverything(t *testing.T) {
	for _, path := range []string{".golangci.yml", "scripts/utils/golangci-lint-version"} {
		plan, err := selectChecks("/product", fixtureGraph(), fixtureGraph(), []byte(path+"\x00"))
		if err != nil || !plan.LintAll {
			t.Fatalf("%s: route = %+v, %v", path, plan, err)
		}
	}
}

func TestMalformedGraphsAndUnsafePathsFailClosed(t *testing.T) {
	for _, input := range []string{"", "{", `{ "ImportPath":"broken", "Incomplete":true }`, `{ "ImportPath":"broken", "Error":{"Err":"bad import"} }`, `{ "ImportPath":"broken", "DepsErrors":[{"Err":"bad dependency"}] }`} {
		t.Run(input, func(t *testing.T) {
			if _, err := decodePackages(strings.NewReader(input)); err == nil {
				t.Fatal("invalid package graph was accepted")
			}
		})
	}
	for _, path := range []string{"../escape.go", "/escape.go", "leaf/../escape.go"} {
		t.Run(path, func(t *testing.T) {
			if _, err := selectChecks("/product", fixtureGraph(), fixtureGraph(), []byte(path+"\x00")); err == nil {
				t.Fatal("unsafe changed path was accepted")
			}
		})
	}
}
