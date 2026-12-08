package mail

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	staleAttachmentStage  = ".mailcli-attachment-0123456789abcdef"
	staleExportStage      = ".mailcli-export-0123456789abcdef.partial"
	stalePublicationStage = ".old.pdf.mailcli-0123456789abcdef01234567"
)

// advanceStageSweepClock moves the sweep's clock past the quiet period; the
// status change time of a fixture cannot be set back.
func advanceStageSweepClock(t *testing.T) {
	t.Helper()
	previous := stageSweepNow
	stageSweepNow = func() time.Time { return time.Now().Add(2 * stageSweepQuietPeriod) }
	t.Cleanup(func() { stageSweepNow = previous })
}

func writeStageFixture(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte("stale stage"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func exportIntoDirectory(t *testing.T, directory, name string) {
	t.Helper()
	exported, err := WriteExclusiveContent(context.Background(), filepath.Join(directory, name), func(writer io.Writer) error {
		_, err := io.WriteString(writer, "exported body")
		return err
	})
	content, readErr := os.ReadFile(filepath.Join(directory, name))
	if err != nil || readErr != nil || string(content) != "exported body" || exported.Size != 13 {
		t.Fatalf("export: %+v, %v, %v", exported, err, readErr)
	}
}

func stageExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// privateAttachmentGateway writes the hidden name with the mode MailCLI's
// own writers use and holds no lock after it returns, like every real
// gateway between its close and the publication's capture.
type privateAttachmentGateway struct {
	gatewayStub
	content       []byte
	afterEvidence func(string) error
}

func (g *privateAttachmentGateway) SaveAttachmentTo(context.Context, string, string, string) error {
	return errors.New("unexpected legacy save")
}

func (g *privateAttachmentGateway) SaveAttachmentToWithEvidence(_ context.Context, _, _ string, path string) (AttachmentEvidence, error) {
	if err := os.WriteFile(path, g.content, 0o600); err != nil {
		return AttachmentEvidence{}, err
	}
	identity, err := os.Lstat(path)
	if err != nil {
		return AttachmentEvidence{}, err
	}
	if g.afterEvidence != nil {
		if err := g.afterEvidence(path); err != nil {
			return AttachmentEvidence{}, err
		}
	}
	digest := sha256.Sum256(g.content)
	return AttachmentEvidence{Path: path, Size: int64(len(g.content)), SHA256: hex.EncodeToString(digest[:]), Identity: identity}, nil
}

func saveIntoDirectory(t *testing.T, service *Service, directory, name string) error {
	t.Helper()
	_, err := service.SaveAttachment(context.Background(), SaveAttachmentRequest{
		MessageRef: "msg_ref", AttachmentID: "attachment-id", OutputPath: filepath.Join(directory, name),
	})
	return err
}

// Each stage name of an ended process is removed by the next save or export
// into its directory; the same file inside the quiet period stays.
func TestSweepRemovesStaleStagesOfEveryName(t *testing.T) {
	for _, stage := range []string{staleAttachmentStage, staleExportStage, stalePublicationStage} {
		for _, trigger := range []string{"export", "save"} {
			t.Run(stage+" by "+trigger, func(t *testing.T) {
				directory := t.TempDir()
				path := filepath.Join(directory, stage)
				writeStageFixture(t, path, 0o600)
				run := func(name string) {
					if trigger == "export" {
						exportIntoDirectory(t, directory, name)
						return
					}
					if err := saveIntoDirectory(t, NewService(&privateAttachmentGateway{content: []byte("saved")}), directory, name); err != nil {
						t.Fatal(err)
					}
				}
				run("young.out")
				if !stageExists(t, path) {
					t.Fatal("a stage inside the quiet period was removed")
				}
				advanceStageSweepClock(t)
				run("stale.out")
				if stageExists(t, path) {
					t.Fatal("the stale stage survived the sweep")
				}
			})
		}
	}
}

// Only files MailCLI provably created are candidates.
func TestSweepLeavesEverythingElseAlone(t *testing.T) {
	directory := t.TempDir()
	advanceStageSweepClock(t)
	writeStageFixture(t, filepath.Join(directory, staleExportStage), 0o644)
	writeStageFixture(t, filepath.Join(directory, ".mailcli-attachment-0123456789abcde"), 0o600)
	writeStageFixture(t, filepath.Join(directory, ".mailcli-export-0123456789abcdef.tmp"), 0o600)
	writeStageFixture(t, filepath.Join(directory, ".mailcli-attachment-FEDCBA9876543210"), 0o600)
	writeStageFixture(t, filepath.Join(directory, "target"), 0o600)
	if err := os.Symlink(filepath.Join(directory, "target"), filepath.Join(directory, staleAttachmentStage)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(directory, stalePublicationStage), 0o700); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	exportIntoDirectory(t, directory, "result.txt")
	after, err := os.ReadDir(directory)
	if err != nil || len(after) != len(before)+1 {
		t.Fatalf("the sweep removed a file it does not own: %d entries before, %d after, %v", len(before), len(after), err)
	}
}

// A stage whose lock another open file description holds belongs to a
// living writer and survives, whatever its age.
func TestSweepLeavesALockedStage(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, staleExportStage)
	writeStageFixture(t, path, 0o600)
	holder, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := holder.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := unix.Flock(int(holder.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	advanceStageSweepClock(t)
	exportIntoDirectory(t, directory, "result.txt")
	if !stageExists(t, path) {
		t.Fatal("the stage of a living writer was removed")
	}
}

// A second save that runs while the first save's hidden file is between the
// gateway's close and the publication's capture leaves it alone; both saves
// succeed. Without the quiet period the second save removes the file and the
// first one fails.
func TestSweepSparesTheHandoffOfALivingSave(t *testing.T) {
	directory := t.TempDir()
	second := NewService(&privateAttachmentGateway{content: []byte("second")})
	first := NewService(&privateAttachmentGateway{content: []byte("first"), afterEvidence: func(string) error {
		return saveIntoDirectory(t, second, directory, "second.out")
	}})
	if err := saveIntoDirectory(t, first, directory, "first.out"); err != nil {
		t.Fatalf("the first save lost its hidden file to the second save's sweep: %v", err)
	}
	for name, want := range map[string]string{"first.out": "first", "second.out": "second"} {
		if content, err := os.ReadFile(filepath.Join(directory, name)); err != nil || string(content) != want {
			t.Fatalf("%s = %q, %v", name, content, err)
		}
	}
}

// Once the publication captured its hidden file it holds the lock, so a
// sweep with an advanced clock leaves the file alone at every later step.
func TestSweepLeavesTheCapturedHiddenFile(t *testing.T) {
	directory := t.TempDir()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	}()
	checked := 0
	setAttachmentPublicationHook(t, func(step, path string) error {
		captured := step == "after-link-temporary" ||
			step == "before-cleanup" && strings.Contains(filepath.Base(path), ".mailcli-")
		if !captured {
			return nil
		}
		previous := stageSweepNow
		stageSweepNow = func() time.Time { return time.Now().Add(time.Hour) }
		sweepStaleStages(root, "")
		stageSweepNow = previous
		if !stageExists(t, path) {
			return errors.New("the sweep removed the captured hidden file at " + step)
		}
		checked++
		return nil
	})
	if err := saveIntoDirectory(t, NewService(&privateAttachmentGateway{content: []byte("captured")}), directory, "captured.out"); err != nil {
		t.Fatal(err)
	}
	if checked != 2 {
		t.Fatalf("the sweep ran at %d hook steps, want 2", checked)
	}
}

// A stage and an output that are two links to one file, as after a kill
// between link and unlink: the sweep drops the stage name only.
func TestSweepKeepsThePublishedLinkOfAStage(t *testing.T) {
	directory := t.TempDir()
	stage := filepath.Join(directory, stalePublicationStage)
	writeStageFixture(t, stage, 0o600)
	if err := os.Link(stage, filepath.Join(directory, "old.pdf")); err != nil {
		t.Fatal(err)
	}
	advanceStageSweepClock(t)
	exportIntoDirectory(t, directory, "result.txt")
	content, err := os.ReadFile(filepath.Join(directory, "old.pdf"))
	if stageExists(t, stage) || err != nil || string(content) != "stale stage" {
		t.Fatalf("stage kept or output damaged: %q, %v", content, err)
	}
}

// A sweep that cannot list the directory changes nothing about the export.
func TestSweepErrorsNeverFailTheExport(t *testing.T) {
	previous := stageSweepReadNames
	stageSweepReadNames = func(*os.File) ([]string, error) { return nil, syscall.EIO }
	t.Cleanup(func() { stageSweepReadNames = previous })
	directory := t.TempDir()
	path := filepath.Join(directory, staleExportStage)
	writeStageFixture(t, path, 0o600)
	advanceStageSweepClock(t)
	exportIntoDirectory(t, directory, "result.txt")
	if !stageExists(t, path) {
		t.Fatal("a failed listing still removed a stage")
	}
}

// The kernel releases the lock of a killed writer: a child process creates
// and locks a stage, is killed with SIGKILL, and the next export removes the
// stage that survived while the child lived.
func TestSweepRemovesTheStageOfAKilledWriter(t *testing.T) {
	if directory := os.Getenv("MAILCLI_STAGE_HOLDER_DIRECTORY"); directory != "" {
		holdLockedStage(directory)
		return
	}
	directory := t.TempDir()
	child := exec.Command(os.Args[0], "-test.run=^TestSweepRemovesTheStageOfAKilledWriter$")
	child.Env = append(os.Environ(), "MAILCLI_STAGE_HOLDER_DIRECTORY="+directory)
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	ready, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || ready != "locked\n" {
		_ = child.Process.Kill()
		t.Fatalf("stage holder did not start: %q, %v", ready, err)
	}
	advanceStageSweepClock(t)
	path := filepath.Join(directory, staleExportStage)
	exportIntoDirectory(t, directory, "alive.txt")
	if !stageExists(t, path) {
		t.Fatal("the stage of the living child was removed")
	}
	if err := child.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("the killed child exited cleanly")
	}
	exportIntoDirectory(t, directory, "after-kill.txt")
	if stageExists(t, path) {
		t.Fatal("the stage of the killed child survived")
	}
}

func holdLockedStage(directory string) {
	path := filepath.Join(directory, staleExportStage)
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		os.Exit(3)
	}
	LockStageFile(file)
	old := time.Now().Add(-time.Hour)
	if os.Chtimes(path, old, old) != nil {
		os.Exit(4)
	}
	if _, err := os.Stdout.WriteString("locked\n"); err != nil {
		os.Exit(5)
	}
	time.Sleep(time.Hour)
	os.Exit(6)
}
