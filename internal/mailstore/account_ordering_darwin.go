//go:build darwin

package mailstore

/*
#cgo LDFLAGS: -framework CoreFoundation
#include <CoreFoundation/CoreFoundation.h>
#include <stdlib.h>

// mailcliParsePropertyList parses XML or binary property list bytes. The
// caller releases a non-NULL result.
static CFPropertyListRef mailcliParsePropertyList(const UInt8 *bytes, CFIndex length) {
	CFDataRef data = CFDataCreate(NULL, bytes, length);
	if (data == NULL) {
		return NULL;
	}
	CFPropertyListRef list = CFPropertyListCreateWithData(NULL, data, kCFPropertyListImmutable, NULL, NULL);
	CFRelease(data);
	return list;
}

// mailcliAccountOrdering returns the element count of the AccountOrdering
// array and sets *array (owned by list), or -1 when list is not a dictionary,
// -2 when the key is missing and -3 when its value is not an array.
static CFIndex mailcliAccountOrdering(CFPropertyListRef list, CFArrayRef *array) {
	if (list == NULL || CFGetTypeID(list) != CFDictionaryGetTypeID()) {
		return -1;
	}
	CFTypeRef value = CFDictionaryGetValue((CFDictionaryRef)list, CFSTR("AccountOrdering"));
	if (value == NULL) {
		return -2;
	}
	if (CFGetTypeID(value) != CFArrayGetTypeID()) {
		return -3;
	}
	*array = (CFArrayRef)value;
	return CFArrayGetCount((CFArrayRef)value);
}

// mailcliCopyArrayString copies a string element as NUL-terminated UTF-8 into
// a malloc buffer the caller frees. It returns NULL with *status 1 for a
// non-string element and 2 for a string over limit bytes or a failed
// conversion.
static char *mailcliCopyArrayString(CFArrayRef array, CFIndex index, CFIndex limit, int *status) {
	CFTypeRef value = CFArrayGetValueAtIndex(array, index);
	if (value == NULL || CFGetTypeID(value) != CFStringGetTypeID()) {
		*status = 1;
		return NULL;
	}
	*status = 2;
	CFStringRef text = (CFStringRef)value;
	CFIndex size = CFStringGetMaximumSizeForEncoding(CFStringGetLength(text), kCFStringEncodingUTF8);
	if (size == kCFNotFound || size > limit) {
		return NULL;
	}
	char *buffer = malloc(size + 1);
	if (buffer == NULL) {
		return NULL;
	}
	if (!CFStringGetCString(text, buffer, size + 1, kCFStringEncodingUTF8)) {
		free(buffer);
		return NULL;
	}
	*status = 0;
	return buffer;
}
*/
import "C"

import (
	"context"
	"fmt"
	"io"
	"os"
	"unsafe"
)

const (
	maximumPreferencesBytes     = 16 << 20
	maximumAccountOrderingCount = 4096
	// A string element may need up to 3 UTF-8 bytes per UTF-16 unit, which
	// CFStringGetMaximumSizeForEncoding reports; 16 KiB bounds an account URL.
	maximumAccountURLBytes = 16 << 10
)

// readAccountOrdering reads the AccountOrdering string array from Mail's XML or
// binary preferences property list in process. It returns the raw string
// elements in order; non-string elements are skipped.
func readAccountOrdering(ctx context.Context, path string) ([]string, error) {
	unavailable := func(cause error) error {
		return operationError(
			"mail_store_preferences_unavailable",
			fmt.Sprintf("cannot read Mail account ordering from %s: %v", path, cause),
		)
	}
	if err := ctx.Err(); err != nil {
		return nil, unavailable(err)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, unavailable(err)
	}
	source, err := io.ReadAll(io.LimitReader(file, maximumPreferencesBytes+1))
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, unavailable(err)
	}
	if len(source) > maximumPreferencesBytes {
		return nil, unavailable(fmt.Errorf("preferences exceed %d bytes", maximumPreferencesBytes))
	}
	if len(source) == 0 {
		return nil, unavailable(fmt.Errorf("preferences file is empty"))
	}
	if err := ctx.Err(); err != nil {
		return nil, unavailable(err)
	}
	list := C.mailcliParsePropertyList((*C.UInt8)(unsafe.Pointer(&source[0])), C.CFIndex(len(source)))
	if list == 0 {
		return nil, unavailable(fmt.Errorf("preferences are not a property list"))
	}
	defer C.CFRelease(C.CFTypeRef(list))
	var array C.CFArrayRef
	count := C.mailcliAccountOrdering(list, &array)
	switch {
	case count == -1:
		return nil, unavailable(fmt.Errorf("preferences are not a dictionary"))
	case count == -2:
		return nil, unavailable(fmt.Errorf("AccountOrdering is missing"))
	case count == -3:
		return nil, operationError("mail_store_preferences_invalid", "mail AccountOrdering property is not an array")
	case count > maximumAccountOrderingCount:
		return nil, operationError("mail_store_preferences_invalid",
			fmt.Sprintf("mail AccountOrdering has more than %d entries", maximumAccountOrderingCount))
	}
	values := make([]string, 0, int(count))
	for index := range count {
		var status C.int
		text := C.mailcliCopyArrayString(array, index, maximumAccountURLBytes, &status)
		if status == 1 {
			continue
		}
		if text == nil {
			return nil, operationError("mail_store_preferences_invalid",
				fmt.Sprintf("mail AccountOrdering entry %d is not readable UTF-8 within %d bytes", index, maximumAccountURLBytes))
		}
		values = append(values, C.GoString(text))
		C.free(unsafe.Pointer(text))
	}
	return values, nil
}
