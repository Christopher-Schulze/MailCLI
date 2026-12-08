package mail

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// stageSweepQuietPeriod covers the moments in which a living save holds no
	// lock on its stage: between the gateway's close and the publication's
	// capture. It never replaces the lock as proof that the owner ended.
	stageSweepQuietPeriod = 60 * time.Second
	// stageSweepMaxCandidates bounds the stage files one sweep inspects.
	stageSweepMaxCandidates = 32
)

var (
	stageSweepNow = time.Now
	// Names only: type, mode and owner come from Fstat on the opened file, and
	// a name listing skips the per-entry stat that ReadDir costs on macOS.
	stageSweepReadNames = func(directory *os.File) ([]string, error) { return directory.Readdirnames(-1) }
)

// LockStageFile takes the exclusive advisory lock that marks a stage file as
// owned by a living process; the kernel releases it when the descriptor
// closes or the process dies. A filesystem without advisory locks leaves the
// stage unlocked, and the sweep's own lock fails there the same way, so such
// a stage is never removed.
func LockStageFile(file *os.File) {
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return
	}
}

// sweepStaleStages removes stage files that a MailCLI process left in the
// output directory when it ended before its cleanup. A candidate has one of
// the three exact stage names, is a regular 0600 file of the calling user,
// has been unchanged for the quiet period and carries no lock. Every error
// leaves the file alone; nothing here can fail the calling save or export.
func sweepStaleStages(root *os.Root, own string) {
	directory, err := root.Open(".")
	if err != nil {
		return
	}
	names, err := stageSweepReadNames(directory)
	if closeErr := directory.Close(); err != nil || closeErr != nil {
		return
	}
	cutoff := stageSweepNow().Add(-stageSweepQuietPeriod)
	inspected := 0
	for _, name := range names {
		if name == own || !mailcliStageName(name) {
			continue
		}
		if inspected++; inspected > stageSweepMaxCandidates {
			return
		}
		removeStaleStage(root, name, cutoff)
	}
}

func removeStaleStage(root *os.Root, name string, cutoff time.Time) {
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return
	}
	defer func() {
		if err := file.Close(); err != nil {
			return
		}
	}()
	var status unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &status); err != nil {
		return
	}
	if status.Mode&unix.S_IFMT != unix.S_IFREG || status.Mode&0o7777 != 0o600 || status.Uid != uint32(os.Geteuid()) ||
		!time.Unix(status.Mtim.Unix()).Before(cutoff) || !time.Unix(status.Ctim.Unix()).Before(cutoff) {
		return
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return
	}
	opened, err := file.Stat()
	if err != nil {
		return
	}
	current, err := root.Lstat(name)
	if err != nil || !os.SameFile(opened, current) {
		return
	}
	if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
}

// mailcliStageName matches the three stage names exactly:
// .mailcli-attachment-<16 hex>, .mailcli-export-<16 hex>.partial and
// .<output name>.mailcli-<24 hex>.
func mailcliStageName(name string) bool {
	if hex, ok := strings.CutPrefix(name, ".mailcli-attachment-"); ok {
		return lowerHex(hex, 16)
	}
	if rest, ok := strings.CutPrefix(name, ".mailcli-export-"); ok {
		hex, partial := strings.CutSuffix(rest, ".partial")
		return partial && lowerHex(hex, 16)
	}
	const marker = ".mailcli-"
	cut := len(name) - len(marker) - 24
	return cut > 1 && name[0] == '.' && name[cut:cut+len(marker)] == marker && lowerHex(name[cut+len(marker):], 24)
}

func lowerHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for index := range len(value) {
		if character := value[index]; (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}
