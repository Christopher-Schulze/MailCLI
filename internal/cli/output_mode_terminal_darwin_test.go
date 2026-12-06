package cli

import (
	"os"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// openTestTerminal returns the subordinate side of a fresh pseudo-terminal,
// the same kind of descriptor writerIsTerminal sees when a person runs the CLI.
func openTestTerminal(t *testing.T) *os.File {
	t.Helper()
	controller, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open pseudo-terminal controller: %v", err)
	}
	t.Cleanup(func() { _ = controller.Close() })
	descriptor := int(controller.Fd())
	if err := unix.IoctlSetInt(descriptor, unix.TIOCPTYGRANT, 0); err != nil {
		t.Fatalf("grant pseudo-terminal: %v", err)
	}
	if err := unix.IoctlSetInt(descriptor, unix.TIOCPTYUNLK, 0); err != nil {
		t.Fatalf("unlock pseudo-terminal: %v", err)
	}
	var name [128]byte
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(descriptor), uintptr(unix.TIOCPTYGNAME), uintptr(unsafe.Pointer(&name[0]))); errno != 0 {
		t.Fatalf("name pseudo-terminal: %v", errno)
	}
	terminal, err := os.OpenFile(unix.ByteSliceToString(name[:]), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { _ = terminal.Close() })
	return terminal
}
