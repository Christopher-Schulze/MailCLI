package cli

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestSkillDocumentationSelfContained(t *testing.T) {
	roots := []string{filepath.Join("..", "..", "skills", "mailcli"), filepath.Join("..", "..", "skills", "mailcli-linux")}
	if installed := os.Getenv("MAILCLI_TEST_SKILL_DIRECTORY"); installed != "" {
		roots = append(roots, installed)
	}
	for _, root := range roots {
		t.Run(root, func(t *testing.T) {
			if err := validateSkillReferences(root); err != nil {
				t.Fatal(err)
			}
			if err := validateSkillBudgets(root); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// skillContractText is the text the macOS skill must keep verbatim across its
// entrypoint and references.
var skillContractText = []string{
	"## Error contract",
	"drafts inspect --ref REF --json",
	"mailcli sync --check",
	"without `--check`",
	"never ask the user to paste account passwords",
	"mailcli send setup",
	"compose_automation_unsupported",
	"data.page.coverage.complete",
	"Never cache `doctor --live`",
}

// linuxSkillContractText is the text the Linux skill must keep verbatim.
var linuxSkillContractText = []string{
	"## Error contract",
	"data.contract_sha256",
	"capabilities schema 3",
	"after 3 identical failures ask the user",
	"mailcli sync --account ACCOUNT --json",
	"--offline",
	"`coverage.sources_complete:true` on every page",
	"--confirm --expected-revision REV",
	"page.enrichment_missing",
}

func TestSkillKeepsContractText(t *testing.T) {
	for _, skill := range []struct {
		name     string
		required []string
	}{
		{name: "mailcli", required: skillContractText},
		{name: "mailcli-linux", required: linuxSkillContractText},
	} {
		documents := skillDocuments(t, skill.name)
		for _, required := range skill.required {
			found := false
			for _, document := range documents {
				found = found || strings.Contains(document, required)
			}
			if !found {
				t.Errorf("skill %s lost required contract text %q", skill.name, required)
			}
		}
	}
}

// skillDocuments returns the entry point and every reference of one skill.
func skillDocuments(t *testing.T, skill string) map[string]string {
	t.Helper()
	root := filepath.Join("..", "..", "skills", skill)
	references, err := filepath.Glob(filepath.Join(root, "references", "*.md"))
	if err != nil || len(references) == 0 {
		t.Fatalf("the %s skill references are missing: %v", skill, err)
	}
	documents := make(map[string]string, len(references)+1)
	for _, path := range append([]string{filepath.Join(root, "SKILL.md")}, references...) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		documents[path] = string(data)
	}
	return documents
}

const (
	skillEntrypointBudgetBytes = 6500
	skillPackageBudgetBytes    = 36400
)

func validateSkillBudgets(root string) error {
	var total int64
	foundEntrypoint := false
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("skill asset is not a regular file: %s", path)
		}
		if path == filepath.Join(root, "SKILL.md") {
			foundEntrypoint = true
			if info.Size() > skillEntrypointBudgetBytes {
				return fmt.Errorf("skill entrypoint is %d bytes, budget %d", info.Size(), skillEntrypointBudgetBytes)
			}
		}
		if info.Size() > skillPackageBudgetBytes-total {
			return fmt.Errorf("complete skill exceeds %d-byte budget at %s", skillPackageBudgetBytes, path)
		}
		total += info.Size()
		return nil
	})
	if err == nil && !foundEntrypoint {
		return fmt.Errorf("skill entrypoint is missing")
	}
	return err
}

// TestSkillIntentBudgets bounds what an agent loads together for the three
// most common intents: the entry point plus the one reference it routes to.
func TestSkillIntentBudgets(t *testing.T) {
	for _, test := range []struct {
		skill     string
		reference string
		budget    int64
	}{
		{skill: "mailcli", reference: "reading.md", budget: 11290},
		{skill: "mailcli", reference: "drafts.md", budget: 10000},
		{skill: "mailcli", reference: "setup.md", budget: 9500},
		{skill: "mailcli-linux", reference: "reading.md", budget: 7300},
		{skill: "mailcli-linux", reference: "drafts.md", budget: 8200},
		{skill: "mailcli-linux", reference: "setup.md", budget: 8400},
	} {
		root := filepath.Join("..", "..", "skills", test.skill)
		var total int64
		for _, path := range []string{filepath.Join(root, "SKILL.md"), filepath.Join(root, "references", test.reference)} {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			total += info.Size()
		}
		if total > test.budget {
			t.Errorf("%s entry plus %s is %d bytes, budget %d", test.skill, test.reference, total, test.budget)
		}
	}
}

func TestSkillBudgetsEnforceExactBoundariesAndAllAssets(t *testing.T) {
	for _, test := range []struct {
		name       string
		entryBytes int
		extraBytes int
		valid      bool
	}{
		{name: "entry boundary", entryBytes: 6500, valid: true},
		{name: "entry overflow", entryBytes: 6501},
		{name: "package boundary", entryBytes: 6500, extraBytes: 29900, valid: true},
		{name: "package overflow", entryBytes: 6500, extraBytes: 29901},
		{name: "non-Markdown assets count", entryBytes: 2000, extraBytes: 34401},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			for path, size := range map[string]int{"SKILL.md": test.entryBytes, "metadata.bin": test.extraBytes} {
				if err := os.WriteFile(filepath.Join(root, path), []byte(strings.Repeat("x", size)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := validateSkillBudgets(root); (err == nil) != test.valid {
				t.Fatalf("validateSkillBudgets = %v, want valid=%t", err, test.valid)
			}
		})
	}
}

func TestSkillRouterMatchesCapabilityInventory(t *testing.T) {
	manifest := mustCapabilities(t)
	root := filepath.Join("..", "..", "skills", "mailcli")
	platform := "macOS"
	ids := skillCommandIDs(manifest)
	if manifest.Limits.Platform == "linux" {
		root = filepath.Join("..", "..", "skills", "mailcli-linux")
		platform = "Linux"
		if !manifest.Limits.OwnsMailIndex {
			// The reduced diagnostic executable is not a packaged mail product.
			ids = expectedLinuxCapabilityCommandIDs(true)
		}
	}
	checkSkillRouter(t, root, platform, ids)

	if binary := os.Getenv("MAILCLI_TEST_SKILL_BINARY"); binary != "" {
		installed := os.Getenv("MAILCLI_TEST_SKILL_DIRECTORY")
		if installed == "" || !filepath.IsAbs(binary) || !filepath.IsAbs(installed) {
			t.Fatal("installed skill verification requires absolute binary and skill paths")
		}
		payload, err := exec.CommandContext(t.Context(), binary, "capabilities", "--json").Output()
		if err != nil {
			t.Fatalf("inspect the packaged CLI: %v", err)
		}
		var response envelope
		if err := json.Unmarshal(payload, &response); err != nil || !response.OK || response.Data.Capabilities == nil {
			t.Fatalf("invalid packaged discovery: %v", err)
		}
		packaged := *response.Data.Capabilities
		switch packaged.Limits.Platform {
		case "darwin":
			checkSkillRouter(t, installed, "macOS", skillCommandIDs(packaged))
		case "linux":
			checkSkillRouter(t, installed, "Linux", skillCommandIDs(packaged))
		default:
			t.Fatalf("unknown packaged platform %q", packaged.Limits.Platform)
		}
	}
}

func skillCommandIDs(manifest capabilityManifest) []string {
	ids := make([]string, 0, len(manifest.Commands))
	for _, command := range manifest.Commands {
		ids = append(ids, command.ID)
	}
	return ids
}

func checkSkillRouter(t *testing.T, root, platform string, ids []string) {
	t.Helper()
	metadata, err := os.ReadFile(filepath.Join(root, "agents", "openai.yaml"))
	if err != nil || !strings.Contains(string(metadata), platform) || !strings.Contains(string(metadata), "$mailcli") {
		t.Fatalf("invalid %s agent metadata in %s: %s, %v", platform, root, metadata, err)
	}
	content, err := os.ReadFile(filepath.Join(root, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(content), "## Choose the command\n")
	end := strings.Index(string(content), "\n## Choose the execution boundary")
	if start < 0 || end <= start {
		t.Fatal("skill command router is missing")
	}
	idPattern := regexp.MustCompile("`([a-z]+(?:[.-][a-z]+)*)`")
	routed := make(map[string]int)
	for line := range strings.SplitSeq(string(content)[start:end], "\n") {
		if !strings.HasPrefix(line, "| ") || strings.HasPrefix(line, "| Intent ") ||
			strings.HasPrefix(line, "| --- ") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) != 5 {
			t.Fatalf("malformed skill router row: %q", line)
		}
		for _, match := range idPattern.FindAllStringSubmatch(cells[2], -1) {
			routed[match[1]]++
		}
	}
	for _, id := range ids {
		if id == "capabilities" { // Capabilities is the router's preflight.
			continue
		}
		if routed[id] != 1 {
			t.Errorf("skill router contains command %q %d times; want once", id, routed[id])
		}
		delete(routed, id)
	}
	for id := range routed {
		t.Errorf("skill router names unpublished command %q", id)
	}
}

// Skill guides use inline relative Markdown file links without fragments.
// Reject unsupported link forms instead of silently passing unverified targets.
func validateSkillReferences(root string) error {
	link := regexp.MustCompile(`\[[^\]\n]+\]\(([^)\n]+)\)`)
	reachable := map[string]bool{"SKILL.md": true}
	queue := []string{"SKILL.md"}
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]
		content, err := readSkillDocument(root, path)
		if err != nil {
			return err
		}
		for _, match := range link.FindAllStringSubmatch(string(content), -1) {
			target := match[1]
			if filepath.IsAbs(target) || strings.ContainsAny(target, "#:<> ") || filepath.Ext(target) != ".md" {
				return fmt.Errorf("%s: unsupported skill link %q; use a relative Markdown file", path, target)
			}
			target = filepath.Clean(filepath.Join(filepath.Dir(path), target))
			if !filepath.IsLocal(target) {
				return fmt.Errorf("%s: skill link escapes the package: %q", path, match[1])
			}
			if !reachable[target] {
				reachable[target] = true
				queue = append(queue, target)
			}
		}
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err == nil && filepath.Ext(path) == ".md" && !reachable[relative] {
			return fmt.Errorf("unreachable skill guide: %s", relative)
		}
		return err
	})
}

func readSkillDocument(root, path string) ([]byte, error) {
	current := root
	for component := range strings.SplitSeq(path, string(filepath.Separator)) {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if err != nil {
			return nil, fmt.Errorf("skill document %s: %w", path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("skill document uses a symlink: %s", path)
		}
	}
	return os.ReadFile(current)
}

func TestSkillReferencesRejectBrokenPackages(t *testing.T) {
	for _, test := range []struct {
		name   string
		link   string
		orphan bool
		valid  bool
	}{
		{name: "complete", link: "references/read.md", valid: true},
		{name: "missing", link: "references/absent.md"},
		{name: "escaping", link: "../outside.md"},
		{name: "absolute", link: "/tmp/outside.md"},
		{name: "unsupported anchor", link: "references/read.md#missing"},
		{name: "orphan", link: "references/read.md", orphan: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "references"), 0700); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{"SKILL.md": "[Read](" + test.link + ")", "references/read.md": "# Read"}
			if test.orphan {
				files["references/orphan.md"] = "# Orphan"
			}
			for path, content := range files {
				if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := validateSkillReferences(root); (err == nil) != test.valid {
				t.Fatalf("validateSkillReferences = %v, want valid=%t", err, test.valid)
			}
		})
	}
}
