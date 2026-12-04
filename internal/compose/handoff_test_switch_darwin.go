//go:build darwin && mailcli_compose_test

package compose

// The mailcli_compose_test build tag compiles the native test switch into the
// bridge: MAILCLI_COMPOSE_TEST_OUTCOME then forces a bridge outcome without
// AppKit UI. Production builds never carry this tag or the switch.

/*
#cgo CFLAGS: -DMAILCLI_COMPOSE_TEST
*/
import "C"
