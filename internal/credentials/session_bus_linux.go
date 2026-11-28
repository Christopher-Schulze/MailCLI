package credentials

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

const (
	serviceName = "org.freedesktop.secrets"
	servicePath = dbus.ObjectPath("/org/freedesktop/secrets")
)

var (
	ErrUntrustedBus       = errors.New("secret service requires a trusted local user session bus")
	ErrServiceConnection  = errors.New("secret service connection failed")
	ErrServiceOwnerChange = errors.New("secret service owner changed during credential access")
)

type localBus struct {
	conn  *dbus.Conn
	owner string
}

// InspectSecretServiceSocket checks a filesystem bus address without dialing
// or looking up the keyring. Abstract addresses can only be checked on connect.
func InspectSecretServiceSocket() error {
	uid := os.Geteuid()
	address, err := localBusAddress(os.Getenv("DBUS_SESSION_BUS_ADDRESS"), uid)
	if err != nil || strings.HasPrefix(address, "@") {
		return err
	}
	var info unix.Stat_t
	if err := unix.Stat(address, &info); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrServiceUnavailable
		}
		return ErrServiceConnection
	}
	if info.Mode&unix.S_IFMT != unix.S_IFSOCK || info.Uid != uint32(uid) {
		return ErrUntrustedBus
	}
	return nil
}

func connectLocalBus(ctx context.Context) (*localBus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	uid := os.Geteuid()
	address, err := localBusAddress(os.Getenv("DBUS_SESSION_BUS_ADDRESS"), uid)
	if err != nil {
		return nil, err
	}
	socket, err := (&net.Dialer{}).DialContext(dialCtx, "unix", address)
	if err != nil {
		if dialCtx.Err() != nil {
			return nil, dialCtx.Err()
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ECONNREFUSED) {
			return nil, ErrServiceUnavailable
		}
		return nil, ErrServiceConnection
	}
	unixSocket, ok := socket.(*net.UnixConn)
	if !ok {
		return nil, errors.Join(ErrUntrustedBus, socket.Close())
	}
	if err := verifyBusPeer(unixSocket, uid); err != nil {
		return nil, errors.Join(err, unixSocket.Close())
	}
	deadline, _ := dialCtx.Deadline()
	if err := unixSocket.SetDeadline(deadline); err != nil {
		return nil, errors.Join(ErrServiceConnection, unixSocket.Close())
	}
	conn, err := dbus.ConnectUnix(unixSocket, dbus.WithContext(ctx), dbus.WithAuth(dbus.AuthExternal(strconv.Itoa(uid))))
	if err != nil {
		// ConnectUnix closes the socket if authentication or Hello fails.
		if dialCtx.Err() != nil {
			return nil, dialCtx.Err()
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, ErrServiceConnection
	}
	if err := unixSocket.SetDeadline(time.Time{}); err != nil {
		return nil, errors.Join(ErrServiceConnection, conn.Close())
	}
	owner, err := secretServiceOwner(dialCtx, conn)
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	var serviceUID uint32
	err = conn.BusObject().CallWithContext(dialCtx, "org.freedesktop.DBus.GetConnectionUnixUser", 0, owner).Store(&serviceUID)
	if err != nil || serviceUID != uint32(uid) {
		return nil, errors.Join(ErrUntrustedBus, conn.Close())
	}
	return &localBus{conn: conn, owner: owner}, nil
}

func localBusAddress(raw string, uid int) (string, error) {
	if raw == "" {
		return filepath.Join("/run/user", strconv.Itoa(uid), "bus"), nil
	}
	if strings.Contains(raw, ";") {
		return "", ErrUntrustedBus
	}
	spec, trailing, _ := strings.Cut(raw, ",")
	if trailing != "" && (!strings.HasPrefix(trailing, "guid=") || strings.Contains(trailing, ",")) {
		return "", ErrUntrustedBus
	}
	kind, encoded, _ := strings.Cut(spec, "=")
	value, err := dbus.UnescapeBusAddressValue(encoded)
	if err != nil || value == "" || strings.ContainsRune(value, 0) {
		return "", ErrUntrustedBus
	}
	switch kind {
	case "unix:path":
		if filepath.IsAbs(value) {
			return value, nil
		}
	case "unix:abstract":
		return "@" + value, nil
	}
	return "", ErrUntrustedBus
}

func verifyBusPeer(socket *net.UnixConn, uid int) error {
	raw, err := socket.SyscallConn()
	if err != nil {
		return ErrUntrustedBus
	}
	var peer *unix.Ucred
	var credentialErr error
	if err := raw.Control(func(fd uintptr) {
		peer, credentialErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil || credentialErr != nil || peer == nil || peer.Uid != uint32(uid) {
		return ErrUntrustedBus
	}
	return nil
}

func secretServiceOwner(ctx context.Context, conn *dbus.Conn) (string, error) {
	var owner string
	err := conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, serviceName).Store(&owner)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if dbusErrorName(err) == "org.freedesktop.DBus.Error.NameHasNoOwner" {
			return "", ErrServiceUnavailable
		}
		return "", ErrServiceConnection
	}
	if !strings.HasPrefix(owner, ":") {
		return "", ErrUntrustedBus
	}
	return owner, nil
}

func (bus *localBus) verifyOwner(ctx context.Context) error {
	owner, err := secretServiceOwner(ctx, bus.conn)
	if errors.Is(err, ErrServiceUnavailable) || (err == nil && owner != bus.owner) {
		return ErrServiceOwnerChange
	}
	return err
}

func dbusErrorName(err error) string {
	var failure dbus.Error
	if errors.As(err, &failure) {
		return failure.Name
	}
	return ""
}
