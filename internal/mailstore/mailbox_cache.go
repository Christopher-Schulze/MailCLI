package mailstore

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	maximumMailboxCacheBytes = 2 * 1024 * 1024
	maxMailboxCacheDepth     = 32
)

// loadMailboxCache returns the account's parsed mailbox cache. A file whose
// identity, size, mode and modification time are unchanged since the last
// parse is served from the store's memo; callers must not modify the result.
func (s *Store) loadMailboxCache(ctx context.Context, accountID string) (mailboxCache, error) {
	if err := ctx.Err(); err != nil {
		return mailboxCache{}, err
	}
	path := filepath.Join(s.versionRoot, accountID, ".mboxCache.plist")
	s.mailboxCacheMemoMu.Lock()
	defer s.mailboxCacheMemoMu.Unlock()
	if entry, ok := s.mailboxCacheMemo[accountID]; ok {
		if info, err := os.Lstat(path); err == nil && sameMailboxCacheVersion(entry.info, info) {
			return entry.cache, nil
		}
		delete(s.mailboxCacheMemo, accountID)
	}
	file, info, err := openRegularPath(s.versionDirectory, s.versionRoot, path)
	if err != nil {
		return mailboxCache{}, fmt.Errorf("open mailbox cache: %w", err)
	}
	if info.Size() < 1 || info.Size() > maximumMailboxCacheBytes {
		resultErr := operationError("mailbox_cache_malformed", "mailbox cache is not a bounded regular file")
		joinCloseError(&resultErr, file, "mailbox cache")
		return mailboxCache{}, resultErr
	}
	cache, err := readMailboxCache(ctx, file, info)
	s.mailboxCacheParses++
	if err != nil {
		return mailboxCache{}, err
	}
	if s.mailboxCacheMemo == nil {
		s.mailboxCacheMemo = make(map[string]mailboxCacheMemoEntry)
	}
	s.mailboxCacheMemo[accountID] = mailboxCacheMemoEntry{cache: cache, info: info}
	return cache, nil
}

// sameMailboxCacheVersion reports whether two observations show the same file
// with unchanged size, mode and modification time.
func sameMailboxCacheVersion(previous os.FileInfo, current os.FileInfo) bool {
	return os.SameFile(previous, current) && previous.Size() == current.Size() &&
		previous.Mode() == current.Mode() && previous.ModTime().Equal(current.ModTime())
}

func readMailboxCache(
	ctx context.Context,
	file *os.File,
	expected os.FileInfo,
) (result mailboxCache, resultErr error) {
	defer closeMailboxCache(&resultErr, file)
	opened, err := file.Stat()
	if err != nil {
		return mailboxCache{}, operationErrorWithCause("invalid_mailbox_cache", "cannot inspect opened mailbox cache", err)
	}
	if !os.SameFile(expected, opened) || expected.Size() != opened.Size() {
		return mailboxCache{}, operationError("invalid_mailbox_cache", "mailbox cache changed while opening")
	}
	cache, err := parseMailboxCacheXML(io.LimitReader(file, maximumMailboxCacheBytes+1))
	if err != nil {
		var typed *Error
		if errors.As(err, &typed) && typed.Code == "mailbox_cache_malformed" {
			return mailboxCache{}, typed
		}
		return mailboxCache{}, operationErrorWithCause("invalid_mailbox_cache", "cannot read mailbox cache", err)
	}
	if err := ctx.Err(); err != nil {
		return mailboxCache{}, err
	}
	return cache, nil
}

func closeMailboxCache(resultErr *error, file *os.File) {
	if err := file.Close(); err != nil {
		if typed, ok := errors.AsType[*Error](*resultErr); ok {
			typed.Message += "; cannot close mailbox cache"
			typed.Err = errors.Join(typed.Err, err)
			return
		}
		*resultErr = errors.Join(*resultErr, fmt.Errorf("close mailbox cache: %w", err))
	}
}

func parseMailboxCacheXML(reader io.Reader) (mailboxCache, error) {
	limited := &io.LimitedReader{R: reader, N: maximumMailboxCacheBytes + 1}
	decoder := xml.NewDecoder(limited)
	root, err := nextPlistStart(decoder)
	if err != nil {
		return mailboxCache{}, normalizeMailboxCacheParseError(err)
	}
	if root.Name.Local != "plist" {
		return mailboxCache{}, mailboxCacheMalformedError("parse mailbox cache: expected plist root", nil)
	}
	dictionary, err := nextPlistStart(decoder)
	if err != nil {
		return mailboxCache{}, normalizeMailboxCacheParseError(err)
	}
	if dictionary.Name.Local != "dict" {
		return mailboxCache{}, mailboxCacheMalformedError("parse mailbox cache: expected root dictionary", nil)
	}
	cache, err := parseMailboxCacheRoot(decoder)
	if err != nil {
		return mailboxCache{}, normalizeMailboxCacheParseError(err)
	}
	if len(cache.Mailboxes) == 0 {
		return mailboxCache{}, mailboxCacheMalformedError("mailbox cache contains no mailbox catalog", nil)
	}
	if err := consumeMailboxCacheEnd(decoder, "plist"); err != nil {
		return mailboxCache{}, normalizeMailboxCacheParseError(err)
	}
	if err := requireMailboxCacheEOF(decoder); err != nil {
		return mailboxCache{}, normalizeMailboxCacheParseError(err)
	}
	if limited.N == 0 {
		return mailboxCache{}, mailboxCacheMalformedError(
			fmt.Sprintf("mailbox cache exceeds %d bytes", maximumMailboxCacheBytes), nil,
		)
	}
	return cache, nil
}

func mailboxCacheMalformedError(message string, cause error) error {
	return operationErrorWithCause("mailbox_cache_malformed", message, cause)
}

func normalizeMailboxCacheParseError(err error) error {
	if err == nil {
		return nil
	}
	var typed *Error
	if errors.As(err, &typed) && typed.Code == "mailbox_cache_malformed" {
		return err
	}
	return mailboxCacheMalformedError("parse mailbox cache: "+err.Error(), err)
}

func consumeMailboxCacheEnd(decoder *xml.Decoder, expected string) error {
	for {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		switch value := token.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(value)) != "" {
				return fmt.Errorf("unexpected plist text before </%s>", expected)
			}
		case xml.Comment, xml.ProcInst:
			continue
		case xml.EndElement:
			if value.Name.Local != expected {
				return fmt.Errorf("expected </%s>, got </%s>", expected, value.Name.Local)
			}
			return nil
		default:
			return fmt.Errorf("expected </%s>", expected)
		}
	}
}

func requireMailboxCacheEOF(decoder *xml.Decoder) error {
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch value := token.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(value)) != "" {
				return fmt.Errorf("trailing non-whitespace plist content")
			}
		case xml.Comment, xml.ProcInst:
			continue
		case xml.StartElement:
			return fmt.Errorf("trailing plist element <%s>", value.Name.Local)
		case xml.EndElement:
			return fmt.Errorf("trailing plist end element </%s>", value.Name.Local)
		default:
			return fmt.Errorf("trailing plist content")
		}
	}
}

func parseMailboxCacheRoot(decoder *xml.Decoder) (mailboxCache, error) {
	var cache mailboxCache
	for {
		key, value, done, err := nextPlistPair(decoder)
		if err != nil || done {
			return cache, err
		}
		if key != "mboxes" {
			if err := decoder.Skip(); err != nil {
				return mailboxCache{}, err
			}
			continue
		}
		if value.Name.Local != "dict" || cache.Mailboxes != nil {
			return mailboxCache{}, fmt.Errorf("mboxes must be one dictionary")
		}
		cache.Mailboxes, err = parseMailboxCacheNodes(decoder, 1)
		if err != nil {
			return mailboxCache{}, err
		}
	}
}

func parseMailboxCacheNodes(decoder *xml.Decoder, depth int) (map[string]mailboxCacheNode, error) {
	nodes := make(map[string]mailboxCacheNode)
	for {
		key, value, done, err := nextPlistPair(decoder)
		if err != nil || done {
			return nodes, err
		}
		if depth > maxMailboxCacheDepth {
			return nil, mailboxCacheDepthError()
		}
		if value.Name.Local != "dict" {
			return nil, fmt.Errorf("mailbox %q must be a dictionary", key)
		}
		node, err := parseMailboxCacheNode(decoder, depth)
		if err != nil {
			return nil, err
		}
		if _, exists := nodes[key]; exists {
			return nil, fmt.Errorf("duplicate mailbox key %q", key)
		}
		nodes[key] = node
	}
}

func parseMailboxCacheNode(decoder *xml.Decoder, depth int) (mailboxCacheNode, error) {
	var node mailboxCacheNode
	for {
		key, value, done, err := nextPlistPair(decoder)
		if err != nil || done {
			return node, err
		}
		switch key {
		case "MailboxPathComponent":
			node.PathComponent, err = decodePlistString(decoder, value)
		case "MailboxUnreadCount":
			node.UnreadCount, err = decodePlistInteger(decoder, value)
		case "IMAPMailboxAttributes":
			node.Attributes, err = decodePlistInteger(decoder, value)
		case "IMAPMailboxChildren":
			if value.Name.Local != "dict" {
				return mailboxCacheNode{}, fmt.Errorf("mailbox children must be a dictionary")
			}
			node.Children, err = parseMailboxCacheNodes(decoder, depth+1)
		default:
			err = decoder.Skip()
		}
		if err != nil {
			return mailboxCacheNode{}, err
		}
	}
}

func mailboxCacheDepthError() error {
	return operationError(
		"mailbox_cache_malformed",
		fmt.Sprintf("mailbox cache nesting exceeds %d levels", maxMailboxCacheDepth),
	)
}

func nextPlistPair(decoder *xml.Decoder) (string, xml.StartElement, bool, error) {
	start, done, err := nextPlistElement(decoder)
	if err != nil || done {
		return "", xml.StartElement{}, done, err
	}
	if start.Name.Local != "key" {
		return "", xml.StartElement{}, false, fmt.Errorf("expected dictionary key, got %s", start.Name.Local)
	}
	key, err := decodePlistString(decoder, start)
	if err != nil {
		return "", xml.StartElement{}, false, err
	}
	value, done, err := nextPlistElement(decoder)
	if err != nil || done {
		return "", xml.StartElement{}, false, fmt.Errorf("dictionary key %q has no value", key)
	}
	return key, value, false, nil
}

func nextPlistStart(decoder *xml.Decoder) (xml.StartElement, error) {
	start, done, err := nextPlistElement(decoder)
	if err != nil {
		return xml.StartElement{}, err
	}
	if done {
		return xml.StartElement{}, fmt.Errorf("unexpected plist end element")
	}
	return start, nil
}

func nextPlistElement(decoder *xml.Decoder) (xml.StartElement, bool, error) {
	for {
		token, err := decoder.Token()
		if err != nil {
			return xml.StartElement{}, false, err
		}
		switch value := token.(type) {
		case xml.StartElement:
			return value, false, nil
		case xml.EndElement:
			return xml.StartElement{}, true, nil
		case xml.CharData:
			if strings.TrimSpace(string(value)) != "" {
				return xml.StartElement{}, false, fmt.Errorf("unexpected plist text")
			}
		}
	}
}

func decodePlistString(decoder *xml.Decoder, start xml.StartElement) (string, error) {
	if start.Name.Local != "key" && start.Name.Local != "string" {
		return "", fmt.Errorf("expected plist string, got %s", start.Name.Local)
	}
	var value string
	if err := decoder.DecodeElement(&value, &start); err != nil {
		return "", err
	}
	return value, nil
}

func decodePlistInteger(decoder *xml.Decoder, start xml.StartElement) (int, error) {
	if start.Name.Local != "integer" {
		return 0, fmt.Errorf("expected plist integer, got %s", start.Name.Local)
	}
	var value string
	if err := decoder.DecodeElement(&value, &start); err != nil {
		return 0, err
	}
	integer, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return 0, fmt.Errorf("parse plist integer: %w", err)
	}
	return integer, nil
}
