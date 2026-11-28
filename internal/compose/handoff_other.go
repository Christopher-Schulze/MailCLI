//go:build !darwin || !cgo

package compose

// Supported reports whether this build includes the native compose adapter.
const Supported = false

// No native invoker is installed on a headless build. Public entry points
// reject before reaching the shared dispatch protocol.
var invokeNativeCompose nativeComposeInvoker
