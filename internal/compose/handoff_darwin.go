package compose

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit -framework Foundation
#include <stdlib.h>
#include "handoff.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"
)

// Supported reports whether this build includes the native compose adapter.
const Supported = true

var invokeNativeCompose nativeComposeInvoker = nativeComposeEmail

func nativeComposeEmail(payload string, cancelRequested <-chan struct{}) (result string, resultErr error) {
	// json.Marshal escapes embedded NUL bytes as \u0000 before this C string
	// boundary, so request data cannot truncate the native payload.
	cancellationRoot, err := os.MkdirTemp("", "mailcli-compose-cancellation-")
	if err != nil {
		return "", fmt.Errorf("create compose cancellation directory: %w", err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, removeComposeCancellationRoot(cancellationRoot))
	}()
	cancellationPath := filepath.Join(cancellationRoot, "requested")
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	writeCancellationMarker := func() {
		marker, createErr := os.OpenFile(cancellationPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if createErr == nil {
			if closeErr := marker.Close(); closeErr != nil {
				return
			}
		} else if !errors.Is(createErr, os.ErrExist) {
			// The native boundary will still return its bounded outcome. The
			// marker is advisory and must never turn into a false success.
			return
		}
	}
	go func() {
		defer close(watchDone)
		select {
		case <-cancelRequested:
			writeCancellationMarker()
		case <-stopWatch:
		}
	}()
	select {
	case <-cancelRequested:
		writeCancellationMarker()
	default:
	}
	defer func() {
		close(stopWatch)
		<-watchDone
	}()
	input := C.CString(payload)
	defer C.free(unsafe.Pointer(input))
	cancelInput := C.CString(cancellationPath)
	defer C.free(unsafe.Pointer(cancelInput))
	output := C.mailcli_compose_email(input, cancelInput)
	if output == nil {
		return "", fmt.Errorf("compose handoff returned no result")
	}
	defer C.free(unsafe.Pointer(output))
	return C.GoString(output), nil
}

func removeComposeCancellationRoot(path string) error {
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("remove compose cancellation directory: %w", err)
	}
	return nil
}
