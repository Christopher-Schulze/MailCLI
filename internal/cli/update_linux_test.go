//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"mailcli/internal/mail"
	"mailcli/internal/privatefile"
)

func TestLinuxDistributionSignedUpdatePreservesMail(t *testing.T) {
	archivePath := os.Getenv("MAILCLI_TEST_LINUX_ARTIFACT")
	if archivePath == "" {
		t.Skip("requires the verified native package from run-linux-distribution-tests.sh")
	}
	archive, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Base(archivePath)
	checksums := []byte(fmt.Sprintf("%x  %s\n%064x  mailcli_%s_linux_riscv64.tar.gz\n",
		sha256.Sum256(archive), artifact, 1, version))
	server := newLinuxDistributionServer(t, artifact, archive, checksums, false)
	environment := linuxDistributionEnvironment(t, server)
	createInstalledUpdateFixture(t, environment, environment.currentVersion, "user-edited skill")

	root, imap, smtp, account, mailcli := newLinuxReviewedSendFixture(t)
	imap.mu.Lock()
	box := imap.boxes["INBOX"]
	box.messages = append(box.messages, mirrorFixtureMail("INBOX", box.next, box.modseq+1))
	box.next++
	box.modseq++
	imap.mu.Unlock()
	mailcli(0, nil, "sync", "--account", account)
	page := mailcli(0, nil, "messages", "list", "--offline")
	ref := restoreFixtureMessageRef(t, page, 1)
	beforeMail := mailcli(0, nil, "messages", "raw", ref, "--offline").Data.RawSource
	draft := createLinuxReviewedFixtureDraft(t, mailcli, mail.DraftInput{AccountRef: account, From: "reader@example.invalid",
		Subject: "Durable upgrade draft", Body: "Must survive an update.", To: []mail.Recipient{{Address: "recipient@example.invalid"}}})
	smtp.setMode("lose-acceptance")
	mailcli(1, nil, "drafts", "send", draft.Ref, "--expected-revision", draft.Revision, "--confirm")
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	before := hashLinuxInstallationData(t, root)
	if len(before) == 0 || beforeMail == nil {
		t.Fatal("the real mail workflow did not populate persistent installation data")
	}

	environment.checkOnly = true
	checked, err := performUpdate(t.Context(), environment, newUpdateReporter(io.Discard, false, false))
	if err != nil || checked.Updated || checked.UpdateAvailable == nil || !*checked.UpdateAvailable {
		t.Fatalf("check-only result: %+v, %v", checked, err)
	}
	if got, err := readInstalledBinaryVersion(t.Context(), environment.executablePath); err != nil || got != environment.currentVersion {
		t.Fatalf("check-only changed the executable: %q, %v", got, err)
	}
	environment.checkOnly = false
	type observation struct {
		result updateResult
		err    error
	}
	observations := make(chan observation, 2)
	for range cap(observations) {
		go func() {
			result, err := performUpdate(t.Context(), environment, newUpdateReporter(io.Discard, false, false))
			observations <- observation{result, err}
		}()
	}
	updates := 0
	for range cap(observations) {
		got := <-observations
		if got.err != nil || got.result.LatestVersion != version {
			t.Fatalf("signed Linux update failed: %+v, %v", got.result, got.err)
		}
		if got.result.Updated {
			updates++
		}
	}
	if updates != 1 {
		t.Fatalf("concurrent updates activated the release %d times", updates)
	}
	if restoreFixtureDigest(t, environment.executablePath) != restoreFixtureDigest(t, os.Getenv("MAILCLI_TEST_MIRROR_BINARY")) {
		t.Fatal("the installed executable differs from the inspected release artifact")
	}
	skill := filepath.Join(environment.homeDirectory, ".agents", "skills", "mailcli", "SKILL.md")
	if contents, err := os.ReadFile(skill); err != nil || string(contents) != "user-edited skill\n" {
		t.Fatal("binary update replaced the user's installed skill")
	}
	if after := hashLinuxInstallationData(t, root); !maps.Equal(before, after) {
		t.Fatal("installing the signed executable changed durable mail, drafts or credentials")
	}
	t.Setenv("MAILCLI_TEST_MIRROR_BINARY", environment.executablePath)
	afterMail := mailcli(0, nil, "messages", "raw", ref, "--offline").Data.RawSource
	if afterMail == nil || *beforeMail != *afterMail {
		t.Fatal("the updated executable could not read the original offline mail")
	}
	if err := os.Remove(environment.executablePath); err != nil {
		t.Fatal(err)
	}
	if after := hashLinuxInstallationData(t, root); !maps.Equal(before, after) {
		t.Fatal("uninstalling the test executable lost durable product data")
	}
}

func TestLinuxDistributionRejectsWrongTargetOrUnverifiedPackage(t *testing.T) {
	root := "mailcli_" + version + "_linux_" + runtime.GOARCH
	archive := buildUpdateArchive(t, map[string]updateArchiveFile{
		root + "/bin/mailcli": {content: testUpdateBinary(version), mode: 0o755},
	})
	manifest := fmt.Sprintf("%x  %s.tar.gz\n", sha256.Sum256(archive), root)
	for _, test := range []struct {
		name, artifact, checksums, code string
		wrongSignature                  bool
	}{
		{"other platform", "mailcli_" + version + "_darwin_arm64.tar.gz", manifest, "update_package_missing", false},
		{"signature mismatch", root + ".tar.gz", manifest, "update_signature_invalid", true},
		{"malformed signed manifest", root + ".tar.gz", manifest + "trailing garbage entries\n", "update_checksum_invalid", false},
		{"duplicate artifact", root + ".tar.gz", manifest + manifest, "update_checksum_invalid", false},
		{"unsafe sibling asset", root + ".tar.gz", manifest + fmt.Sprintf("%064x  %s/../asset\n", 1, root), "update_checksum_invalid", false},
		{"foreign version sibling", root + ".tar.gz", manifest + fmt.Sprintf("%064x  mailcli_0.0.1_linux_arm64.tar.gz\n", 1), "update_checksum_invalid", false},
		{"checksum mismatch", root + ".tar.gz", strings.Repeat("0", 64) + "  " + root + ".tar.gz\n", "update_checksum_mismatch", false},
		{"not a Linux ELF", root + ".tar.gz", manifest, "update_package_invalid", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newLinuxDistributionServer(t, test.artifact, archive, []byte(test.checksums), test.wrongSignature)
			environment := linuxDistributionEnvironment(t, server)
			createInstalledUpdateFixture(t, environment, environment.currentVersion, "owned skill")
			t.Setenv("XDG_STATE_HOME", filepath.Join(environment.homeDirectory, "state"))
			old := restoreFixtureDigest(t, environment.executablePath)
			if _, err := performUpdate(t.Context(), environment, newUpdateReporter(io.Discard, false, false)); errorCode(err) != test.code {
				t.Fatalf("expected %s, got %v", test.code, err)
			}
			if restoreFixtureDigest(t, environment.executablePath) != old {
				t.Fatal("a rejected package changed the previous runnable installation")
			}
		})
	}
	t.Run("non-executable installed target", func(t *testing.T) {
		server := newLinuxDistributionServer(t, root+".tar.gz", archive, []byte(manifest), false)
		environment := linuxDistributionEnvironment(t, server)
		createInstalledUpdateFixture(t, environment, environment.currentVersion, "owned skill")
		t.Setenv("XDG_STATE_HOME", filepath.Join(environment.homeDirectory, "state"))
		if err := os.Chmod(environment.executablePath, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := performUpdate(t.Context(), environment, newUpdateReporter(io.Discard, false, false))
		if errorCode(err) != "update_install_failed" || err.Error() != "the existing Linux binary is not an owned executable regular file" {
			t.Fatalf("expected installed target validation before the version probe, got %v", err)
		}
	})
}

func TestLinuxDistributionManagedSkillSharesBinaryOutcome(t *testing.T) {
	archivePath := os.Getenv("MAILCLI_TEST_LINUX_ARTIFACT")
	if archivePath == "" {
		t.Skip("requires the native signed package fixture")
	}
	installedBinary := os.Getenv("MAILCLI_TEST_SKILL_BINARY")
	data, err := privatefile.Read(t.Context(), os.Getenv("MAILCLI_TEST_MANAGED_SKILL_STATE"), managedSkillReceiptName(installedBinary), managedSkillBound)
	if err != nil {
		t.Fatal(err)
	}
	expectedSkill, expectedDigest, err := parseScopedManagedSkillReceipt(data, installedBinary)
	if err != nil || expectedSkill != os.Getenv("MAILCLI_TEST_SKILL_DIRECTORY") {
		t.Fatalf("first install registered the wrong Skill identity: %v", err)
	}
	if actual, err := managedSkillDigest(expectedSkill, ""); err != nil || actual != expectedDigest {
		t.Fatalf("shell installer and updater disagree on the Skill fingerprint: %v", err)
	}
	archive, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Base(archivePath)
	checksums := fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(archive), artifact)
	server := newLinuxDistributionServer(t, artifact, archive, checksums, false)
	for _, test := range []struct {
		name, status, policy string
		installSkill         bool
		editSkill            bool
	}{
		{"identified package", "updated", "managed", true, false},
		{"user edit", "preserved_modified", "managed", true, true},
		{"previous binary only", "not_installed", "", false, false},
		{"explicit opt-out", "not_installed", "opt_out", false, false},
		{"unbound legacy receipt", "preserved_unmanaged", "legacy", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			environment := linuxDistributionEnvironment(t, server)
			stateBase := filepath.Join(environment.homeDirectory, "state")
			t.Setenv("XDG_STATE_HOME", stateBase)
			if test.installSkill {
				createInstalledUpdateFixture(t, environment, environment.currentVersion, "prior Linux Skill")
			} else {
				if err := os.MkdirAll(filepath.Dir(environment.executablePath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(environment.executablePath, []byte(testUpdateBinary(environment.currentVersion)), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			target := filepath.Join(environment.homeDirectory, ".agents", "skills", "mailcli")
			state := filepath.Join(stateBase, "mailcli")
			switch test.policy {
			case "managed":
				recordLinuxSkillFixture(t, state, environment.executablePath, target)
			case "legacy":
				recordLinuxSkillFixture(t, state, "", target)
			case "opt_out":
				if err := privatefile.Update(t.Context(), state, managedSkillReceiptName(environment.executablePath), managedSkillBound, func([]byte) ([]byte, error) {
					return []byte("2\nopt_out\n" + environment.executablePath + "\n" + target + "\n\n"), nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if test.editSkill {
				if err := os.WriteFile(filepath.Join(target, "SKILL.md"), []byte("operator edit\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var previous string
			if test.installSkill {
				var err error
				previous, err = managedSkillDigest(target, "")
				if err != nil {
					t.Fatal(err)
				}
			}
			result, err := performUpdate(t.Context(), environment, newUpdateReporter(io.Discard, false, false))
			if err != nil || !result.Updated || result.SkillStatus != test.status {
				t.Fatalf("managed Linux Skill update: %+v, %v", result, err)
			}
			if !test.installSkill {
				if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("binary-only update created a Skill")
				}
				return
			}
			current, err := managedSkillDigest(target, "")
			if err != nil {
				t.Fatal(err)
			}
			if test.editSkill || test.policy == "legacy" {
				if current != previous {
					t.Fatal("a preserved Skill was overwritten")
				}
				return
			}
			if current != expectedDigest || current == previous {
				t.Fatalf("installed Skill does not match the verified Linux package: %s, want %s", current, expectedDigest)
			}
			payload, err := privatefile.Read(t.Context(), state, managedSkillReceiptName(environment.executablePath), managedSkillBound)
			if err != nil || string(payload) != "2\nmanaged\n"+environment.executablePath+"\n"+target+"\n"+current+"\n" {
				t.Fatal("managed Skill fingerprint was not advanced")
			}
		})
	}
}

func TestLinuxDistributionManagedSkillRecoversInterruptedPair(t *testing.T) {
	for _, test := range []struct {
		name, interruptedCleanup        string
		candidateInstalled, nonUTF8Path bool
	}{
		{"binary not activated", "", false, false},
		{"binary activated", "", true, false},
		{"binary activated and backup removed", "removed", true, false},
		{"binary activated and backup partly removed", "retiring", true, false},
		{"binary activated at a non-UTF-8 path", "", true, true},
		{"previous global journal", "legacy", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if test.nonUTF8Path {
				root = filepath.Join(root, "owned-\xff")
				if err := os.Mkdir(root, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			environment := updateEnvironment{homeDirectory: root, executablePath: filepath.Join(root, "bin", "mailcli")}
			createInstalledUpdateFixture(t, environment, "0.0.1", "previous Skill")
			stateBase := filepath.Join(root, "state")
			t.Setenv("XDG_STATE_HOME", stateBase)
			target := filepath.Join(root, ".agents", "skills", "mailcli")
			state := filepath.Join(stateBase, "mailcli")
			binary := environment.executablePath
			receiptName := managedSkillReceiptName(binary)
			pendingName := receiptName + "-pending"
			recordLinuxSkillFixture(t, state, binary, target)
			pkg := filepath.Join(root, "package")
			source := filepath.Join(pkg, "bin", "mailcli")
			pkgSkill := filepath.Join(pkg, "skills", "mailcli")
			for _, path := range []string{filepath.Dir(source), pkgSkill} {
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			newBin, newSkill := []byte(testUpdateBinary("0.0.2")), []byte("candidate Skill\n")
			if err := os.WriteFile(source, newBin, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(pkgSkill, "SKILL.md"), newSkill, 0o600); err != nil {
				t.Fatal(err)
			}
			_, pending, err := prepareManagedSkill(t.Context(), state, source, environment.executablePath, root)
			if err != nil || pending == nil {
				t.Fatalf("managed preparation failed: %+v, %v", pending, err)
			}
			if test.interruptedCleanup == "legacy" {
				recordLinuxSkillFixture(t, state, "", target)
				if err := os.Rename(filepath.Join(state, pendingName), filepath.Join(state, managedSkillPending)); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(state, receiptName)); err != nil {
					t.Fatal(err)
				}
				pendingName = managedSkillPending
			}
			if err := exchangeManagedSkill(*pending); err != nil {
				t.Fatal(err)
			}
			expected, expectedBinary := "previous Skill\n", "0.0.1"
			if test.candidateInstalled {
				if err := os.Rename(source, environment.executablePath); err != nil {
					t.Fatal(err)
				}
				expected, expectedBinary = string(newSkill), "0.0.2"
			}
			stage := filepath.Join(filepath.Dir(target), pending.Stage)
			switch test.interruptedCleanup {
			case "removed":
				recordLinuxSkillFixture(t, state, binary, target)
				if err := os.RemoveAll(stage); err != nil {
					t.Fatal(err)
				}
			case "retiring":
				recordLinuxSkillFixture(t, state, binary, target)
				retired := filepath.Join(stage, "retired")
				if err := os.Rename(filepath.Join(stage, "skill"), retired); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(retired, "SKILL.md")); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(filepath.Join(state, pendingName))
			if err != nil {
				t.Fatal(err)
			}
			if err := recoverPortableSkill(t.Context(), root, filepath.Join(root, "independent", "bin", "mailcli")); err != nil {
				t.Fatalf("another prefix could not proceed while the original recovery was pending: %v", err)
			}
			if after, err := os.ReadFile(filepath.Join(state, pendingName)); err != nil || string(after) != string(before) {
				t.Fatalf("another prefix changed the pending recovery: %v", err)
			}
			if err := recoverPortableSkill(t.Context(), root, environment.executablePath); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(target, "SKILL.md"))
			if err != nil || string(got) != expected {
				t.Fatalf("recovery did not pair the Skill with the retained binary: %q, %v", got, err)
			}
			if installed, err := readInstalledBinaryVersion(t.Context(), environment.executablePath); err != nil || installed != expectedBinary {
				t.Fatalf("recovery changed the executable: %q, %v", installed, err)
			}
			if _, err := os.Lstat(filepath.Join(state, pendingName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("settled Skill transaction retained pending state")
			}
			if _, err := os.Lstat(stage); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("settled Skill transaction retained its private stage")
			}
		})
	}
}

func recordLinuxSkillFixture(t *testing.T, state, binary, target string) {
	t.Helper()
	digest, err := managedSkillDigest(target, "")
	if err != nil {
		t.Fatal(err)
	}
	name, content := managedSkillReceiptName(binary), "2\nmanaged\n"+binary+"\n"+target+"\n"+digest+"\n"
	if binary == "" {
		name, content = managedSkillReceipt, "1\n"+target+"\n"+digest+"\n"
	}
	if err := privatefile.Update(t.Context(), state, name, managedSkillBound, func([]byte) ([]byte, error) {
		return []byte(content), nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLinuxDistributionInterruptedActivation(t *testing.T) {
	packaged := os.Getenv("MAILCLI_TEST_MIRROR_BINARY")
	if packaged == "" || os.Getenv("MAILCLI_TEST_MIRROR_SYSCALLS") != "1" {
		t.Skip("requires the verified package and strace")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, fault string
		killed      bool
	}{
		{"rollback after activation fsync failure", "fsync:error=EIO:when=5", false},
		{"process killed after atomic rename", "fsync:signal=SIGKILL:when=5", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "owned-installation")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			installed := filepath.Join(root, "mailcli")
			if err := os.WriteFile(installed, []byte(testUpdateBinary("0.0.1")), 0o755); err != nil {
				t.Fatal(err)
			}
			before := restoreFixtureDigest(t, installed)
			child := exec.CommandContext(t.Context(), "strace", "-f", "-qq", "-e", "trace=fsync,execve", "-e", "inject="+test.fault,
				executable, "-test.run=^TestLinuxDistributionInstallerFaultProcess$")
			child.Env = append(os.Environ(), "GOMAXPROCS=1", "MAILCLI_TEST_ACTIVATION_PATH="+installed)
			output, err := child.CombinedOutput()
			if (err != nil) != test.killed {
				t.Fatalf("unexpected installer fault process outcome: %v, %s", err, output)
			}
			got := restoreFixtureDigest(t, installed)
			if !test.killed && got != before {
				t.Fatal("a reported activation durability failure did not roll back")
			}
			if !test.killed && strings.Contains(string(output), fmt.Sprintf("execve(%q,", installed)) {
				t.Fatal("a failed directory sync launched the installed candidate")
			}
			if test.killed {
				if got != restoreFixtureDigest(t, packaged) {
					t.Fatal("an interruption after rename left a partial executable")
				}
				prior, err := filepath.Glob(filepath.Join(root, ".mailcli-update-*", "previous"))
				if err != nil || len(prior) != 1 || restoreFixtureDigest(t, prior[0]) != before {
					t.Fatal("the interruption did not preserve an exact recovery copy of the previous executable")
				}
			}
		})
	}
}

func TestLinuxDistributionInstallerFaultProcess(t *testing.T) {
	installed := os.Getenv("MAILCLI_TEST_ACTIVATION_PATH")
	if installed == "" {
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(installed), "update.lock"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	err = runPortableBinaryInstaller(t.Context(), os.Getenv("MAILCLI_TEST_MIRROR_BINARY"), installed, version, lock)
	if !errors.Is(err, syscall.EIO) {
		t.Errorf("expected a genuine fsync failure after activation: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Error(err)
	}
}

func newLinuxDistributionServer(t *testing.T, asset string, archive, checksums []byte, badKey bool) *updateTestServer {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signature := ed25519.Sign(private, checksums)
	if badKey {
		public, _, err = ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
	}
	var server *httptest.Server
	server = httptest.NewTLSServer(updateTestHandler(func() string { return server.URL }, version, asset, archive, checksums,
		[]byte(base64.StdEncoding.EncodeToString(signature)+"\n"), nil))
	t.Cleanup(server.Close)
	return &updateTestServer{Server: server, publicKey: public}
}

func linuxDistributionEnvironment(t *testing.T, server *updateTestServer) updateEnvironment {
	t.Helper()
	environment := updateTestEnvironment(t, server, "0.0.1")
	environment.operatingSystem, environment.architecture = "linux", runtime.GOARCH
	environment.urlPolicy.allowHTTP = false
	environment.client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		return secureUpdateRedirectWithPolicy(request, via, environment.urlPolicy)
	}
	configurePlatformUpdateEnvironment(&environment)
	return environment
}

func hashLinuxInstallationData(t *testing.T, root string) map[string][32]byte {
	t.Helper()
	hashes := make(map[string][32]byte)
	for _, area := range []string{"config", "data", "state"} {
		if err := filepath.WalkDir(filepath.Join(root, area), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type().IsRegular() && !strings.HasSuffix(entry.Name(), ".lock") && !strings.HasSuffix(entry.Name(), "-shm") {
				hashes[path] = restoreFixtureDigest(t, path)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	return hashes
}
