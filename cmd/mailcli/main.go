package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"mailcli/internal/cli"
	"mailcli/internal/keychain"
	"mailcli/internal/mail"
	"mailcli/internal/mailstore"
	"mailcli/internal/transport/imapclient"
	"mailcli/internal/transport/smtpclient"
)

func main() {
	applyDefaultGCPercent(os.LookupEnv)
	os.Exit(run())
}

func runWithFactories(
	newFallback func() mail.FallbackGateway,
	newTransport func() *invocationTransport,
) int {
	return runWithConfigFactory(newFallback, newTransport, mailstore.DefaultConfig)
}

func runWithConfigFactory(
	newFallback func() mail.FallbackGateway,
	newTransport func() *invocationTransport,
	newConfig func() (mailstore.Config, error),
) int {
	args, jsonOutput, err := cli.ResolveOutputMode(os.Args[1:], os.Stdout, os.Getenv("MAILCLI_OUTPUT"))
	if err != nil {
		if jsonOutput {
			if cli.WriteFailureEnvelope(os.Stdout, cli.AttemptedCommand(args), "invalid_argument", err.Error()) != 0 {
				return 1
			}
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		return 2
	}
	if !cli.RequiresMainThread(args) {
		runtime.UnlockOSThread()
	}
	ctx, stopSignals := commandSignalContext(context.Background(), args)
	code := 0
	if !cli.RequiresMailService(args) {
		transport := newTransport()
		code = runInvocation(ctx, mail.NewServiceWithTransport(nil, "", transport.SendTransport), args, jsonOutput, transport, nil)
	} else {
		config, err := newConfig()
		if err != nil {
			if jsonOutput {
				normalized, _ := cli.NormalizeGlobalJSON(args)
				cli.WriteFailureEnvelope(os.Stdout, cli.AttemptedCommand(normalized), cli.InitializationErrorCode(err), err.Error())
				code = 1
			} else {
				fmt.Fprintln(os.Stderr, err)
				code = 1
			}
		} else {
			var fallback mail.FallbackGateway
			if newFallback != nil {
				fallback = newFallback()
			}
			storeCtx, cancelStoreOpen := context.WithTimeout(ctx, 15*time.Second)
			transport := newTransport()
			config.AccountBindings = transport.AccountBindings
			client := mailstore.NewClient(storeCtx, fallback, config, transport.SendTransport)
			cancelStoreOpen()
			mailService := mail.NewServiceWithTransport(client, "", transport.SendTransport)
			code = runInvocation(ctx, mailService, args, jsonOutput, transport, client)
		}
	}
	stopSignals()
	return code
}

// commandSignalContext cancels the returned context on the first SIGINT or
// SIGTERM for commands that honor cancellation. The default handlers are
// restored before the cancellation becomes visible, so a second signal always
// terminates a process whose path does not stop.
func commandSignalContext(parent context.Context, args []string) (context.Context, context.CancelFunc) {
	if !cli.RequiresSignalContext(args) {
		return parent, func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-signals:
		case <-ctx.Done():
		}
		signal.Stop(signals)
		cancel()
	}()
	return ctx, cancel
}

func runInvocation(
	ctx context.Context,
	mailService *mail.Service,
	args []string,
	jsonOutput bool,
	transport *invocationTransport,
	store *mailstore.Client,
) int {
	if store != nil {
		ctx = store.WithAccountBindingSnapshot(ctx)
	}
	jsonBuffer := cli.NewJSONOutput(os.Stdout)
	output := io.Writer(os.Stdout)
	if jsonOutput {
		output = jsonBuffer
	}
	code := cli.Run(ctx, mailService, args, output, os.Stderr)
	cleanupErr := transport.Close()
	if store != nil {
		cleanupErr = errors.Join(cleanupErr, store.Close())
	}
	if jsonOutput {
		return jsonBuffer.Finalize(args, code, cleanupErr, os.Stderr)
	}
	if cleanupErr != nil {
		label := "close Mail transport:"
		if store != nil {
			label = "close Mail resources:"
		}
		fmt.Fprintln(os.Stderr, label, cleanupErr)
		if code == 0 {
			code = 1
		}
	}
	return code
}

type invocationTransport struct {
	mail.SendTransport
	closeOnce     sync.Once
	closeResource func() error
	closeErr      error
}

func (t *invocationTransport) Close() error {
	t.closeOnce.Do(func() {
		if t.closeResource != nil {
			t.closeErr = t.closeResource()
		}
	})
	return t.closeErr
}

// newInvocationTransport builds the direct SMTP/IMAP send transport with
// keychain credentials and owns its IMAP pool for one invocation. It performs
// no I/O until a send actually runs.
func newInvocationTransport() *invocationTransport {
	imap := newInvocationImapClient()
	return &invocationTransport{
		Submitter:       smtpclient.New(),
		Mirror:          imap,
		Credentials:     keychain.New(),
		AccountBindings: mail.DefaultAccountBindingStore(),
		Imap:            imap,
		closeResource:   imap.Close,
	}
}

// newInvocationImapClient wires the CLI-safe IMAP client: the default pool
// plus a required per-account mutation lock across MailCLI processes.
func newInvocationImapClient() *imapclient.Client {
	return newInvocationImapClientWith(os.UserConfigDir, imapclient.NewWithOptions)
}

func newInvocationImapClientWith(
	userConfigDir func() (string, error),
	newClient func(imapclient.ClientOptions) (*imapclient.Client, error),
) *imapclient.Client {
	if mutationLockDisabled() {
		return imapclient.New()
	}
	root, err := userConfigDir()
	if err != nil {
		return imapclient.NewWithMutationLockSetupError(fmt.Errorf("resolve user configuration directory: %w", err))
	}
	client, err := newClient(imapclient.ClientOptions{
		MutationLockDir: filepath.Join(root, "MailCLI"),
	})
	if err != nil {
		return imapclient.NewWithMutationLockSetupError(fmt.Errorf("initialize lock directory %q: %w", filepath.Join(root, "MailCLI"), err))
	}
	return client
}

func mutationLockDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MAILCLI_IMAP_MUTATION_LOCK"))) {
	case "0", "off", "false", "no":
		return true
	}
	return false
}
