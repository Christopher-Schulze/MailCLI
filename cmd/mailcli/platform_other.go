//go:build !linux

package main

import (
	"mailcli/internal/mail"
	"mailcli/internal/mailapp"
)

func run() int {
	return runWithFallbackFactory(func() mail.FallbackGateway {
		return mailapp.NewClient()
	})
}

func runWithFallbackFactory(newFallback func() mail.FallbackGateway) int {
	return runWithFactories(newFallback, newInvocationTransport)
}
