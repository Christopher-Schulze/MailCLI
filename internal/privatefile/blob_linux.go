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
	ErrBlobLength     = errors.New("private blob length differs from its declared length")
	ErrBlobHash       = errors.New("private blob hash differs from its address")
	ErrBlobFilesystem = errors.New("private blob filesystem lacks durable no-clobber publication")
)

// BlobPublication names a published blob. Length is the published byte count;
// a publication that only proves an existing blob may leave it zero.
type BlobPublication struct {
	Digest string
	Stamp  string
	Length int64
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
		return value != '-' && (value < '0' || value > '9') && (value < 'A' || value > 'F')
	})
}

// PublishBlob stores the bytes source delivers until EOF in the account's
// content-addressed namespace; more than maximum fail with ErrBlobLength. A
// successful return means the file and directory entries are synced.
func PublishBlob(ctx context.Context, root *os.File, namespace string, source io.Reader, maximum int64) (_ BlobPublication, resultErr error) {
	batch, err := OpenBlobBatch(root, namespace)
	if err != nil {
		return BlobPublication{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, batch.Close()) }()
	published, err := batch.PublishUpTo(ctx, source, maximum)
	if err != nil {
		return BlobPublication{}, err
	}
	if err := batch.Sync(); err != nil {
		return BlobPublication{}, err
	}
	return published, nil
}

// BlobBatch publishes several blobs into one namespace. Publish syncs each
// blob's data and names it; Sync then syncs every changed directory once. A
// caller references the batch's blobs only after Sync returned.
type BlobBatch struct {
	root, objects, account *os.File
	namespace              string
	shards                 map[string]*os.File
}

func OpenBlobBatch(root *os.File, namespace string) (_ *BlobBatch, resultErr error) {
	if !validBlobNamespace(namespace) {
		return nil, errors.New("invalid private blob publication")
	}
	objects, err := openBlobDirectory(root, "objects", true)
	if err != nil {
		return nil, err
	}
	account, err := openBlobDirectory(objects, namespace, true)
	if err != nil {
		return nil, errors.Join(err, objects.Close())
	}
	return &BlobBatch{root: root, objects: objects, account: account, namespace: namespace, shards: map[string]*os.File{}}, nil
}

func (batch *BlobBatch) Close() error {
	result := errors.Join(batch.account.Close(), batch.objects.Close())
	for _, shard := range batch.shards {
		result = errors.Join(result, shard.Close())
	}
	return result
}

// Sync proves the batch's directories are still the named ones and syncs the
// account directory and every shard that received a blob, each once.
func (batch *BlobBatch) Sync() error {
	for prefix, shard := range batch.shards {
		if err := verifyBlobDirectories(batch.root, batch.objects, batch.account, shard, batch.namespace, prefix); err != nil {
			return &PublicationError{Err: err}
		}
	}
	// openChildDirectory already synced the parent of any directory it created.
	for _, shard := range batch.shards {
		if err := shard.Sync(); err != nil {
			return &PublicationError{Err: err}
		}
	}
	if err := batch.account.Sync(); err != nil {
		return &PublicationError{Err: err}
	}
	return nil
}

func (batch *BlobBatch) shard(prefix string) (*os.File, error) {
	if shard := batch.shards[prefix]; shard != nil {
		return shard, nil
	}
	shard, err := openBlobDirectory(batch.account, prefix, true)
	if err != nil {
		return nil, err
	}
	batch.shards[prefix] = shard
	return shard, nil
}

// Publish stores exact source bytes and syncs them. Their directory entries
// are durable only after Sync.
func (batch *BlobBatch) Publish(ctx context.Context, source io.Reader, length int64) (BlobPublication, error) {
	if length < 0 {
		return BlobPublication{}, errors.New("invalid private blob publication")
	}
	return batch.publish(ctx, source, length, length)
}

// PublishUpTo publishes the bytes source delivers until EOF, whatever their
// count; more than maximum bytes fail with ErrBlobLength.
func (batch *BlobBatch) PublishUpTo(ctx context.Context, source io.Reader, maximum int64) (BlobPublication, error) {
	return batch.publish(ctx, source, -1, maximum)
}

// publish stores source up to maximum bytes; a non-negative length demands
// exactly that count.
func (batch *BlobBatch) publish(ctx context.Context, source io.Reader, length, maximum int64) (_ BlobPublication, resultErr error) {
	if source == nil || maximum < 0 || maximum > 1<<30 || length > maximum {
		return BlobPublication{}, errors.New("invalid private blob publication")
	}
	account := batch.account
	temporary := ".incoming." + rand.Text()
	file, err := openPrivate(account, temporary, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return BlobPublication{}, err
	}
	pending := true
	defer func() {
		if pending {
			resultErr = errors.Join(resultErr, unlinkIncomingBlob(account, temporary, file))
		}
		resultErr = errors.Join(resultErr, file.Close())
	}()
	hash := sha256.New()
	count, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(blobContextReader{ctx: ctx, source: source}, maximum+1))
	if err != nil {
		return BlobPublication{}, err
	}
	if count > maximum || length >= 0 && count != length {
		return BlobPublication{}, ErrBlobLength
	}
	length = count
	if err := errors.Join(ctx.Err(), file.Sync()); err != nil {
		return BlobPublication{}, err
	}
	var written unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &written); err != nil {
		return BlobPublication{}, err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	shard, err := batch.shard(digest[:2])
	if err != nil {
		return BlobPublication{}, err
	}
	if err := errors.Join(ctx.Err(), sameEntry(int(account.Fd()), temporary, file)); err != nil {
		return BlobPublication{}, err
	}
	var stamp string
	err = unix.Renameat2(int(account.Fd()), temporary, int(shard.Fd()), digest, unix.RENAME_NOREPLACE)
	switch {
	case errors.Is(err, unix.EEXIST):
		stamp, err = inspectBlob(ctx, shard, digest, length, "", io.Discard, -1)
	case errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EINVAL), errors.Is(err, unix.EOPNOTSUPP):
		stamp, err = publishUnnamedBlob(ctx, file, shard, digest, length)
	case errors.Is(err, unix.EXDEV):
		return BlobPublication{}, errors.Join(ErrBlobFilesystem, err)
	case err != nil:
		return BlobPublication{}, err
	default:
		pending = false
		stamp, err = publishedBlobStamp(shard, digest, file, &written)
	}
	if err != nil {
		return BlobPublication{}, err
	}
	if pending {
		if err := unlinkIncomingBlob(account, temporary, file); err != nil {
			return BlobPublication{}, &PublicationError{Err: err}
		}
		pending = false
	}
	return BlobPublication{Digest: digest, Stamp: stamp, Length: length}, nil
}

func unlinkIncomingBlob(account *os.File, name string, file *os.File) error {
	if err := sameEntry(int(account.Fd()), name, file); err != nil {
		return err
	}
	return unix.Unlinkat(int(account.Fd()), name, 0)
}

func publishedBlobStamp(shard *os.File, digest string, file *os.File, written *unix.Stat_t) (string, error) {
	if err := sameEntry(int(shard.Fd()), digest, file); err != nil {
		return "", &PublicationError{Err: err}
	}
	var published unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &published); err != nil {
		return "", &PublicationError{Err: err}
	}
	if published.Size != written.Size || published.Mtim != written.Mtim || published.Mode != written.Mode ||
		published.Uid != written.Uid || published.Nlink != 1 {
		return "", &PublicationError{Err: ErrChanged}
	}
	return privateBlobStamp(&published), nil
}

func publishUnnamedBlob(ctx context.Context, source, shard *os.File, digest string, length int64) (_ string, resultErr error) {
	fd, err := unix.Openat(int(shard.Fd()), ".", unix.O_TMPFILE|unix.O_WRONLY|unix.O_CLOEXEC, 0o600)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EISDIR) || errors.Is(err, unix.EOPNOTSUPP) {
		return "", errors.Join(ErrBlobFilesystem, err)
	}
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), "unnamed private blob")
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	hash := sha256.New()
	read := blobContextReader{ctx: ctx, source: io.NewSectionReader(source, 0, length+1)}
	count, err := io.Copy(io.MultiWriter(file, hash), read)
	if err != nil {
		return "", err
	}
	if count != length {
		return "", ErrBlobLength
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		return "", ErrBlobHash
	}
	if err := errors.Join(ctx.Err(), file.Sync()); err != nil {
		return "", err
	}
	var written unix.Stat_t
	if err := unix.Fstat(fd, &written); err != nil {
		return "", err
	}
	if written.Mode != unix.S_IFREG|0o600 || written.Uid != uint32(os.Geteuid()) || written.Nlink != 0 {
		return "", ErrUnsafe
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// The proc descriptor allows an unprivileged owner to link the unnamed
	// inode directly. The final digest is its first and only directory entry.
	descriptor := fmt.Sprintf("/proc/self/fd/%d", fd)
	err = unix.Linkat(unix.AT_FDCWD, descriptor, int(shard.Fd()), digest, unix.AT_SYMLINK_FOLLOW)
	switch {
	case errors.Is(err, unix.EEXIST):
		return inspectBlob(ctx, shard, digest, length, "", io.Discard, -1)
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EXDEV):
		return "", errors.Join(ErrBlobFilesystem, err)
	case err != nil:
		return "", err
	default:
		return publishedBlobStamp(shard, digest, file, &written)
	}
}

// ReadVerifiedBlobPrefix retains a bounded prefix. A new inode or changed
// stamp is verified by hashing the entire pinned file before returning bytes.
func ReadVerifiedBlobPrefix(ctx context.Context, root *os.File, namespace, digest string, length, maximum int64, stamp string) ([]byte, string, error) {
	if maximum < 1 || length < 0 || length > 1<<30 {
		return nil, "", errors.New("invalid private blob prefix bound")
	}
	if length <= maximum {
		stamp = ""
	}
	prefix := make([]byte, int(min(length, maximum)))
	writer := &blobSliceWriter{remaining: prefix}
	observed, err := inspectAccountBlob(ctx, root, namespace, digest, length, stamp, writer, int64(len(prefix)))
	if err != nil {
		return nil, "", err
	}
	return prefix, observed, nil
}

// VerifyBlob reuses a previously verified stamp while the pinned file's
// identity and change times agree. New or changed files are verified by hash.
func VerifyBlob(ctx context.Context, root *os.File, namespace, digest string, length int64, verifiedStamp string) (string, error) {
	return inspectAccountBlob(ctx, root, namespace, digest, length, verifiedStamp, io.Discard, -1)
}

// OpenVerifiedBlob pins the verified content address for bounded streaming.
// Each read checks the inode after reading and discards bytes from a changed inode.
func OpenVerifiedBlob(ctx context.Context, root *os.File, namespace, digest string, length int64, stamp string) (io.ReadSeekCloser, error) {
	if length < 0 || length > 1<<30 {
		return nil, errors.New("invalid private blob length")
	}
	var file *os.File
	var expected *unix.Stat_t
	_, err := withAccountBlobShard(ctx, root, namespace, digest, func(shard *os.File) (string, error) {
		var err error
		file, err = openPrivate(shard, digest, unix.O_RDONLY)
		if err != nil {
			return "", err
		}
		expected, _, err = inspectOpenBlob(ctx, shard, file, digest, length, stamp, io.Discard, -1)
		if err != nil {
			return "", err
		}
		_, err = file.Seek(0, io.SeekStart)
		return "", err
	}, false)
	if err != nil {
		if file != nil {
			err = errors.Join(err, file.Close())
		}
		return nil, err
	}
	return &verifiedBlobReader{file: file, identity: *expected}, nil
}

type verifiedBlobReader struct {
	file     *os.File
	identity unix.Stat_t
}

func (reader *verifiedBlobReader) Read(data []byte) (int, error) {
	count, err := reader.file.Read(data)
	var current unix.Stat_t
	if statErr := unix.Fstat(int(reader.file.Fd()), &current); statErr != nil {
		return 0, errors.Join(err, statErr)
	}
	if !sameDocumentIdentity(&reader.identity, &current) {
		return 0, ErrChanged
	}
	return count, err
}

func (reader *verifiedBlobReader) Seek(offset int64, whence int) (int64, error) {
	return reader.file.Seek(offset, whence)
}

func (reader *verifiedBlobReader) Close() error { return reader.file.Close() }

func inspectAccountBlob(ctx context.Context, root *os.File, namespace, digest string, length int64,
	verifiedStamp string, destination io.Writer, prefixLength int64) (string, error) {
	if length < 0 || length > 1<<30 {
		return "", errors.New("invalid private blob length")
	}
	return withAccountBlobShard(ctx, root, namespace, digest, func(shard *os.File) (string, error) {
		return inspectBlob(ctx, shard, digest, length, verifiedStamp, destination, prefixLength)
	}, false)
}

// CheckBlobStamp confirms that a previously verified inode still occupies its
// content address. Callers can use it inside a short attachment transaction.
func CheckBlobStamp(ctx context.Context, root *os.File, namespace, digest, stamp string) error {
	if stamp == "" {
		return ErrChanged
	}
	return useStampedBlob(ctx, root, namespace, digest, stamp, false)
}

// RemoveVerifiedBlob removes exactly the inode previously verified by the
// caller. An empty stamp represents a separately observed missing object.
func RemoveVerifiedBlob(ctx context.Context, root *os.File, namespace, digest, stamp string) error {
	err := useStampedBlob(ctx, root, namespace, digest, stamp, true)
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrChanged) {
		return nil
	}
	return err
}

func useStampedBlob(ctx context.Context, root *os.File, namespace, digest, stamp string, remove bool) error {
	_, err := withAccountBlobShard(ctx, root, namespace, digest, func(shard *os.File) (_ string, resultErr error) {
		file, err := openPrivate(shard, digest, unix.O_RDONLY)
		if err != nil {
			return "", err
		}
		defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
		expected, err := documentIdentity(shard, digest)
		if err != nil {
			return "", err
		}
		if expected == nil || privateBlobStamp(expected) != stamp {
			return "", ErrChanged
		}
		if err := errors.Join(ctx.Err(), sameEntry(int(shard.Fd()), digest, file), verifyDocumentIdentity(shard, digest, expected)); err != nil {
			return "", err
		}
		if !remove {
			return "", nil
		}
		if err := unix.Unlinkat(int(shard.Fd()), digest, 0); err != nil {
			return "", err
		}
		return "", shard.Sync()
	}, remove)
	return err
}

func withAccountBlobShard(ctx context.Context, root *os.File, namespace, digest string,
	visit func(*os.File) (string, error), verifyBefore bool) (_ string, resultErr error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !validBlobNamespace(namespace) || len(digest) != sha256.Size*2 || strings.ToLower(digest) != digest {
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
	if verifyBefore {
		if err := verifyBlobDirectories(root, objects, account, shard, namespace, digest[:2]); err != nil {
			return "", err
		}
	}
	stamp, err := visit(shard)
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
	return len(data), nil
}

func inspectBlob(ctx context.Context, shard *os.File, digest string, length int64, verifiedStamp string,
	destination io.Writer, prefixLength int64) (_ string, resultErr error) {
	file, err := openPrivate(shard, digest, unix.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	_, stamp, err := inspectOpenBlob(ctx, shard, file, digest, length, verifiedStamp, destination, prefixLength)
	return stamp, err
}

func inspectOpenBlob(ctx context.Context, shard, file *os.File, digest string, length int64, verifiedStamp string,
	destination io.Writer, prefixLength int64) (*unix.Stat_t, string, error) {
	expected, err := documentIdentity(shard, digest)
	if err != nil {
		return nil, "", err
	}
	if expected == nil {
		return nil, "", ErrChanged
	}
	if expected.Size != length {
		return nil, "", ErrBlobLength
	}
	stamp := privateBlobStamp(expected)
	if prefixLength >= 0 && stamp == verifiedStamp {
		if _, err := io.CopyN(destination, blobContextReader{ctx: ctx, source: file}, prefixLength); err != nil {
			return nil, "", err
		}
	} else if stamp != verifiedStamp {
		hash := sha256.New()
		count, err := io.Copy(io.MultiWriter(destination, hash), io.LimitReader(blobContextReader{ctx: ctx, source: file}, length+1))
		if err != nil {
			return nil, "", err
		}
		if count != length {
			return nil, "", ErrBlobLength
		}
		if hex.EncodeToString(hash.Sum(nil)) != digest {
			return nil, "", ErrBlobHash
		}
	}
	if err := errors.Join(sameEntry(int(shard.Fd()), digest, file), verifyDocumentIdentity(shard, digest, expected), ctx.Err()); err != nil {
		return nil, "", err
	}
	return expected, stamp, nil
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
