package privatefile

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

var (
	ErrBlobLength = errors.New("private blob length differs from its declared length")
	ErrBlobHash   = errors.New("private blob hash differs from its address")
)

type BlobPublication struct {
	Digest string
	Stamp  string
}

type blobContextReader struct {
	ctx    context.Context
	source io.Reader
}

func (r blobContextReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.source.Read(buffer)
}

func openBlobDirectory(parent *os.File, name string, create bool) (*os.File, error) {
	directory, err := openChildDirectory(int(parent.Fd()), name, create)
	if err != nil {
		return nil, err
	}
	if err := validatePrivate(directory, true); err != nil {
		return nil, errors.Join(err, directory.Close())
	}
	return directory, nil
}

func validBlobNamespace(namespace string) bool {
	return len(namespace) == 36 && !strings.ContainsFunc(namespace, func(value rune) bool {
		return value != '-' && !(value >= '0' && value <= '9') && !(value >= 'A' && value <= 'F')
	})
}

// PublishBlob stores exact source bytes in the account's content-addressed
// namespace. A successful return means the file and directory entries are synced.
func PublishBlob(ctx context.Context, root *os.File, namespace string, source io.Reader, length int64) (_ BlobPublication, resultErr error) {
	if !validBlobNamespace(namespace) || source == nil || length < 0 || length > 1<<30 {
		return BlobPublication{}, errors.New("invalid private blob publication")
	}
	objects, err := openBlobDirectory(root, "objects", true)
	if err != nil {
		return BlobPublication{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, objects.Close()) }()
	account, err := openBlobDirectory(objects, namespace, true)
	if err != nil {
		return BlobPublication{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, account.Close()) }()

	temporary := ".incoming." + rand.Text()
	file, err := openPrivate(account, temporary, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return BlobPublication{}, err
	}
	pending := true
	defer func() {
		if pending {
			if err := sameEntry(int(account.Fd()), temporary, file); err != nil {
				resultErr = errors.Join(resultErr, err)
			} else {
				resultErr = errors.Join(resultErr, unix.Unlinkat(int(account.Fd()), temporary, 0))
			}
		}
		resultErr = errors.Join(resultErr, file.Close())
	}()
	hash := sha256.New()
	count, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(blobContextReader{ctx: ctx, source: source}, length+1))
	if err != nil {
		return BlobPublication{}, err
	}
	if count != length {
		return BlobPublication{}, ErrBlobLength
	}
	if err := errors.Join(ctx.Err(), file.Sync()); err != nil {
		return BlobPublication{}, err
	}
	var written unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &written); err != nil {
		return BlobPublication{}, err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	shard, err := openBlobDirectory(account, digest[:2], true)
	if err != nil {
		return BlobPublication{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, shard.Close()) }()
	if err := errors.Join(ctx.Err(), sameEntry(int(account.Fd()), temporary, file)); err != nil {
		return BlobPublication{}, err
	}
	var stamp string
	err = unix.Renameat2(int(account.Fd()), temporary, int(shard.Fd()), digest, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EEXIST) {
		stamp, err = inspectBlob(ctx, shard, digest, length, "", io.Discard, -1)
		if err != nil {
			return BlobPublication{}, err
		}
	} else if err != nil {
		return BlobPublication{}, err
	} else {
		pending = false
		if err := sameEntry(int(shard.Fd()), digest, file); err != nil {
			return BlobPublication{}, &PublicationError{Err: err}
		}
		var published unix.Stat_t
		if err := unix.Fstat(int(file.Fd()), &published); err != nil {
			return BlobPublication{}, &PublicationError{Err: err}
		}
		if published.Size != written.Size || published.Mtim != written.Mtim {
			return BlobPublication{}, &PublicationError{Err: ErrChanged}
		}
		stamp = privateBlobStamp(&published)
	}
	if err := verifyBlobDirectories(root, objects, account, shard, namespace, digest[:2]); err != nil {
		return BlobPublication{}, &PublicationError{Err: err}
	}
	if err := errors.Join(shard.Sync(), account.Sync(), objects.Sync(), root.Sync()); err != nil {
		return BlobPublication{}, &PublicationError{Err: err}
	}
	return BlobPublication{Digest: digest, Stamp: stamp}, nil
}

// ReadBlob verifies the account's immutable source against its exact length and
// SHA-256 before returning any bytes. Callers supply an interactive memory limit.
func ReadBlob(ctx context.Context, root *os.File, namespace, digest string, length, maximum int64) ([]byte, error) {
	if maximum < 0 || length < 0 || length > maximum || length > 1<<30 {
		return nil, errors.New("invalid private blob read bound")
	}
	payload := make([]byte, int(length))
	writer := &blobSliceWriter{remaining: payload}
	if _, err := inspectAccountBlob(ctx, root, namespace, digest, length, "", writer, -1); err != nil {
		return nil, err
	}
	return payload, nil
}

// ReadVerifiedBlobPrefix reads bounded bytes from an unchanged, previously
// verified source. A shorter object is verified by hash during the copy.
func ReadVerifiedBlobPrefix(ctx context.Context, root *os.File, namespace, digest string, length, maximum int64, stamp string) ([]byte, error) {
	if maximum < 1 || length < 0 || length > 1<<30 {
		return nil, errors.New("invalid private blob prefix bound")
	}
	if length <= maximum {
		return ReadBlob(ctx, root, namespace, digest, length, maximum)
	}
	prefix := make([]byte, int(maximum))
	writer := &blobSliceWriter{remaining: prefix}
	if _, err := inspectAccountBlob(ctx, root, namespace, digest, length, stamp, writer, maximum); err != nil {
		return nil, err
	}
	return prefix, nil
}

// VerifyBlob reuses a previously verified stamp while the pinned file's
// identity and change times agree. New or changed files are verified by hash.
func VerifyBlob(ctx context.Context, root *os.File, namespace, digest string, length int64, verifiedStamp string) (string, error) {
	return inspectAccountBlob(ctx, root, namespace, digest, length, verifiedStamp, io.Discard, -1)
}

func inspectAccountBlob(ctx context.Context, root *os.File, namespace, digest string, length int64,
	verifiedStamp string, destination io.Writer, prefixLength int64) (_ string, resultErr error) {
	if !validBlobNamespace(namespace) || len(digest) != sha256.Size*2 || strings.ToLower(digest) != digest ||
		length < 0 || length > 1<<30 {
		return "", errors.New("invalid private blob identity")
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", err
	}
	objects, err := openBlobDirectory(root, "objects", false)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, objects.Close()) }()
	account, err := openBlobDirectory(objects, namespace, false)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, account.Close()) }()
	shard, err := openBlobDirectory(account, digest[:2], false)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, shard.Close()) }()
	stamp, err := inspectBlob(ctx, shard, digest, length, verifiedStamp, destination, prefixLength)
	if err != nil {
		return "", err
	}
	if err := verifyBlobDirectories(root, objects, account, shard, namespace, digest[:2]); err != nil {
		return "", err
	}
	return stamp, nil
}

type blobSliceWriter struct {
	remaining []byte
}

func (writer *blobSliceWriter) Write(data []byte) (int, error) {
	count := copy(writer.remaining, data)
	writer.remaining = writer.remaining[count:]
	if count != len(data) {
		return count, ErrBlobLength
	}
	return count, nil
}

func inspectBlob(ctx context.Context, shard *os.File, digest string, length int64, verifiedStamp string,
	destination io.Writer, prefixLength int64) (_ string, resultErr error) {
	file, err := openPrivate(shard, digest, unix.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	expected, err := documentIdentity(shard, digest)
	if err != nil {
		return "", err
	}
	if expected == nil {
		return "", ErrChanged
	}
	if expected.Size != length {
		return "", ErrBlobLength
	}
	stamp := privateBlobStamp(expected)
	if prefixLength >= 0 {
		if stamp != verifiedStamp {
			return "", ErrChanged
		}
		if _, err := io.CopyN(destination, blobContextReader{ctx: ctx, source: file}, prefixLength); err != nil {
			return "", err
		}
	} else if stamp != verifiedStamp {
		hash := sha256.New()
		count, err := io.Copy(io.MultiWriter(destination, hash), io.LimitReader(blobContextReader{ctx: ctx, source: file}, length+1))
		if err != nil {
			return "", err
		}
		if count != length {
			return "", ErrBlobLength
		}
		if hex.EncodeToString(hash.Sum(nil)) != digest {
			return "", ErrBlobHash
		}
	}
	if err := errors.Join(sameEntry(int(shard.Fd()), digest, file), verifyDocumentIdentity(shard, digest, expected), ctx.Err()); err != nil {
		return "", err
	}
	return stamp, nil
}

func privateBlobStamp(stat *unix.Stat_t) string {
	return fmt.Sprintf("%x:%x:%d:%d:%d:%d:%d", stat.Dev, stat.Ino, stat.Size,
		stat.Mtim.Sec, stat.Mtim.Nsec, stat.Ctim.Sec, stat.Ctim.Nsec)
}

func verifyBlobDirectories(root, objects, account, shard *os.File, namespace, prefix string) error {
	return errors.Join(
		sameEntry(int(root.Fd()), "objects", objects),
		sameEntry(int(objects.Fd()), namespace, account),
		sameEntry(int(account.Fd()), prefix, shard),
	)
}
