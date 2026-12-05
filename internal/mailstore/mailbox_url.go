package mailstore

import (
	"fmt"
	"net/url"
	"strings"
)

type mailboxLocation struct {
	Scheme      string
	AccountID   string
	RawPath     []string
	VisiblePath []string
}

const mailboxAccountRootSQLName = "mailcli_mailbox_account_root"

// mailboxAccountRoot normalizes only the authority for SQL membership.
// Full path validation remains mandatory after selection so an unsafe path
// in an active account produces a schema error rather than disappearing.
func mailboxAccountRoot(value string) string {
	separator := strings.Index(value, "://")
	if separator < 1 {
		return ""
	}
	pathIndex := strings.IndexByte(value[separator+3:], '/')
	if pathIndex < 0 {
		return ""
	}
	location, err := parseAccountRoot(value[:separator+3+pathIndex] + "/")
	if err != nil {
		return ""
	}
	return location.rootKey()
}

func (m mailboxLocation) rootKey() string {
	return m.Scheme + "://" + strings.ToUpper(m.AccountID)
}

func parseAccountRoot(value string) (mailboxLocation, error) {
	location, escapedPath, err := splitMailboxURL(value)
	if err != nil {
		return mailboxLocation{}, fmt.Errorf("parse account root URL: %w", err)
	}
	if escapedPath != "/" {
		return mailboxLocation{}, fmt.Errorf("account root URL must end at its authority")
	}
	return location, nil
}

func parseMailboxURL(value string) (mailboxLocation, error) {
	location, escapedPath, err := splitMailboxURL(value)
	if err != nil {
		return mailboxLocation{}, fmt.Errorf("parse mailbox URL: %w", err)
	}
	escapedPath = strings.TrimPrefix(escapedPath, "/")
	if escapedPath == "" || strings.HasSuffix(escapedPath, "/") {
		return mailboxLocation{}, fmt.Errorf("mailbox URL has an empty path")
	}
	segments := strings.Split(escapedPath, "/")
	location.RawPath = make([]string, 0, len(segments))
	for _, encoded := range segments {
		segment, err := url.PathUnescape(encoded)
		if err != nil {
			return mailboxLocation{}, fmt.Errorf("decode mailbox URL segment: %w", err)
		}
		if err := validatePathSegment(segment); err != nil {
			return mailboxLocation{}, err
		}
		location.RawPath = append(location.RawPath, segment)
	}
	location.VisiblePath = append([]string(nil), location.RawPath...)
	if len(location.VisiblePath) > 1 && location.VisiblePath[0] == "[Gmail]" {
		location.VisiblePath = location.VisiblePath[1:]
	}
	return location, nil
}

// labelMembersSQL selects the messages that labels attach to the mailboxes
// matched by mailboxPredicate ("= ?" or "IN (?,...)"). It keeps only messages
// whose physical mailbox URL has the same account authority as the label
// mailbox: a label row crossing accounts is inconsistent Envelope Index data
// and never projects another account's message. Every label path uses it or
// labelExistsSQL. The joined message is aliased "labeled", so a predicate
// may also filter it ("= ? AND labeled.deleted = 0").
func labelMembersSQL(mailboxPredicate string) string {
	return `SELECT label.message_id FROM labels label
		JOIN messages labeled ON labeled.ROWID = label.message_id
		JOIN mailboxes physical ON physical.ROWID = labeled.mailbox
		JOIN mailboxes logical ON logical.ROWID = label.mailbox_id
		WHERE label.mailbox_id ` + mailboxPredicate + `
		  AND ` + mailboxAccountSQL("physical.url") + ` = ` + mailboxAccountSQL("logical.url")
}

// labelExistsSQL tests whether a label attaches the message row aliased
// messageAlias to the mailbox mailboxExpr, with the same account boundary as
// labelMembersSQL. A point check uses it to probe one label key instead of
// materializing every member of a large label.
func labelExistsSQL(messageAlias string, mailboxExpr string) string {
	return `EXISTS (SELECT 1 FROM labels label
		JOIN mailboxes physical ON physical.ROWID = ` + messageAlias + `.mailbox
		JOIN mailboxes logical ON logical.ROWID = label.mailbox_id
		WHERE label.message_id = ` + messageAlias + `.ROWID AND label.mailbox_id = ` + mailboxExpr + `
		  AND ` + mailboxAccountSQL("physical.url") + ` = ` + mailboxAccountSQL("logical.url") + `)`
}

// mailboxAccountSQL extracts the upper-cased authority between "://" and the
// next "/" of a mailbox URL column, as splitMailboxURL does.
func mailboxAccountSQL(column string) string {
	rest := "substr(" + column + ", instr(" + column + ", '://') + 3)"
	return "upper(substr(" + rest + ", 1, instr(" + rest + ", '/') - 1))"
}

func splitMailboxURL(value string) (mailboxLocation, string, error) {
	separator := strings.Index(value, "://")
	if separator < 1 {
		return mailboxLocation{}, "", fmt.Errorf("mailbox URL has no scheme separator")
	}
	scheme := ""
	switch {
	case strings.EqualFold(value[:separator], "imap"):
		scheme = "imap"
	case strings.EqualFold(value[:separator], "local"):
		scheme = "local"
	default:
		return mailboxLocation{}, "", fmt.Errorf("unsupported mailbox URL scheme %q", value[:separator])
	}
	remainder := value[separator+3:]
	pathIndex := strings.IndexByte(remainder, '/')
	if pathIndex < 0 {
		return mailboxLocation{}, "", fmt.Errorf("mailbox URL has no path")
	}
	authority := remainder[:pathIndex]
	escapedPath := remainder[pathIndex:]
	if !validUUID(authority) {
		return mailboxLocation{}, "", fmt.Errorf("mailbox URL authority is not a UUID")
	}
	if strings.ContainsAny(escapedPath, "?#") || containsASCIIControl(value) {
		return mailboxLocation{}, "", fmt.Errorf("mailbox URL contains unsupported data")
	}
	return mailboxLocation{Scheme: scheme, AccountID: strings.ToUpper(authority)}, escapedPath, nil
}

// validatePathSegment rejects path segments that escape their directory.
// The typed invalid_path_segment code doubles as the account-catalog
// degrade cause for poisoned cache components.
func validatePathSegment(value string) error {
	if value == "" || value == "." || value == ".." {
		return operationError("invalid_path_segment", "mailbox URL contains an unsafe path segment")
	}
	if strings.ContainsAny(value, "/\x00") || containsASCIIControl(value) {
		return operationError("invalid_path_segment", "mailbox URL segment escapes its directory")
	}
	return nil
}

func containsASCIIControl(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] < 0x20 || value[index] == 0x7f {
			return true
		}
	}
	return false
}

func validUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for index, character := range value {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			if character != '-' {
				return false
			}
			continue
		}
		if (character < '0' || character > '9') &&
			(character < 'a' || character > 'f') &&
			(character < 'A' || character > 'F') {
			return false
		}
	}
	return true
}
