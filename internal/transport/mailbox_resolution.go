package transport

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"
)

type mailboxRole string

const (
	mailboxRoleSent    mailboxRole = "Sent"
	mailboxRoleTrash   mailboxRole = "Trash"
	mailboxRoleJunk    mailboxRole = "Junk"
	mailboxRoleDrafts  mailboxRole = "Drafts"
	mailboxRoleArchive mailboxRole = "Archive"
)

var mailboxRoleAliases = map[mailboxRole][]string{
	mailboxRoleSent: {
		"sent", "sent mail", "sent messages", "gesendet", "gesendete elemente",
	},
	mailboxRoleTrash: {
		"trash", "bin", "deleted", "deleted messages", "papierkorb", "gelöschte elemente",
	},
	mailboxRoleJunk:    {"junk", "spam"},
	mailboxRoleDrafts:  {"drafts", "entwürfe"},
	mailboxRoleArchive: {"archive", "archiv"},
}

var mailboxRoleFlags = map[mailboxRole]string{
	mailboxRoleSent:    "\\Sent",
	mailboxRoleTrash:   "\\Trash",
	mailboxRoleJunk:    "\\Junk",
	mailboxRoleDrafts:  "\\Drafts",
	mailboxRoleArchive: "\\Archive",
}

var mailboxRoleOrder = []mailboxRole{
	mailboxRoleSent, mailboxRoleTrash, mailboxRoleJunk, mailboxRoleDrafts, mailboxRoleArchive,
}

var mailboxRoleFallbacks = map[mailboxRole][]string{
	mailboxRoleSent: {
		"Sent", "Sent Mail", "Sent Messages", "Gesendet", "Gesendete Elemente", "[Gmail]/Sent Mail",
	},
	mailboxRoleTrash: {
		"Trash", "Bin", "Deleted", "Deleted Messages", "[Gmail]/Trash", "[Gmail]/Papierkorb",
		"Papierkorb", "Gelöschte Elemente", "INBOX.Trash",
	},
	mailboxRoleJunk: {
		"Junk", "Spam", "[Gmail]/Spam",
	},
	mailboxRoleDrafts: {
		"Drafts", "Entwürfe", "[Gmail]/Drafts",
	},
	mailboxRoleArchive: {
		"Archive", "Archiv", "[Gmail]/All Mail",
	},
}

// ResolveMailboxPath maps an account-relative local mailbox path to exactly
// one server mailbox. Exact path matches are preferred over role heuristics;
// every ambiguous candidate set is rejected with its sorted evidence.
func ResolveMailboxPath(mailboxes []MailboxInfo, path []string) (string, error) {
	if len(path) == 0 || (len(path) == 1 && strings.EqualFold(path[0], "INBOX")) {
		return resolveInboxMailbox(mailboxes)
	}
	if invalidMailboxPath(path) {
		return "", &TransportError{
			Code:    CodeIMAPInvalidValue,
			Message: "mailbox path contains an empty segment",
		}
	}

	if exact := exactMailboxPathMatches(mailboxes, path); len(exact) > 0 {
		return chooseMailbox(exact, "exact account-relative mailbox path", CodeIMAPMailboxNotFound)
	}
	if canonical := canonicalMailboxPathMatches(mailboxes, path); len(canonical) > 0 {
		return chooseMailbox(canonical, "canonically equivalent account-relative mailbox path", CodeIMAPMailboxNotFound)
	}

	if role, ok := mailboxRoleForPath(path); ok {
		flagged := matchingMailboxNames(mailboxes, func(mailbox MailboxInfo) bool {
			return hasMailboxFlag(mailbox, mailboxRoleFlags[role])
		})
		if len(flagged) > 0 {
			return chooseMailbox(flagged, string(role)+" special-use mailbox", CodeIMAPMailboxNotFound)
		}
		fallbacks := mailboxRoleFallbacks[role]
		if heuristic := matchingMailboxNames(mailboxes, func(mailbox MailboxInfo) bool {
			return containsMailboxName(fallbacks, mailbox)
		}); len(heuristic) > 0 {
			return chooseMailbox(heuristic, string(role)+" localized mailbox name", CodeIMAPMailboxNotFound)
		}
	}

	if len(path) == 1 {
		leaf := path[0]
		if heuristic := matchingMailboxNames(mailboxes, func(mailbox MailboxInfo) bool {
			return mailboxLegacy(mailbox) && equalFoldedCanonicalMailboxName(mailboxLeaf(mailboxWireName(mailbox)), leaf)
		}); len(heuristic) > 0 {
			return chooseMailbox(heuristic, "mailbox leaf name", CodeIMAPMailboxNotFound)
		}
	}

	return "", &TransportError{
		Code: CodeIMAPMailboxNotFound,
		Message: fmt.Sprintf(
			"no IMAP mailbox matches account-relative path %q; use an exact mailbox path from the mailbox listing",
			strings.Join(path, "/"),
		),
	}
}

// ResolveMailboxPathForMutation refuses canonical collisions even when the
// local path byte-matches one server mailbox. Read selection remains unchanged.
func ResolveMailboxPathForMutation(mailboxes []MailboxInfo, path []string) (string, error) {
	selected, err := ResolveMailboxPath(mailboxes, path)
	if err != nil {
		return "", err
	}
	return rejectCanonicalMailboxCollision(mailboxes, selected, path)
}

func rejectCanonicalMailboxCollision(mailboxes []MailboxInfo, selected string, requestedPaths ...[]string) (string, error) {
	for _, mailbox := range mailboxes {
		if mailboxWireName(mailbox) != selected {
			continue
		}
		paths := append(mailboxDisplayPaths(mailbox), requestedPaths...)
		candidates := make([]string, 0)
		for _, path := range paths {
			candidates = append(candidates, canonicalMailboxPathMatches(mailboxes, path)...)
		}
		sort.Strings(candidates)
		unique := candidates[:0]
		for _, candidate := range candidates {
			if len(unique) == 0 || unique[len(unique)-1] != candidate {
				unique = append(unique, candidate)
			}
		}
		if len(unique) > 1 {
			return "", ambiguousMailboxError(unique, "canonically equivalent mutation mailbox")
		}
	}
	return selected, nil
}

// ResolveSentMailbox selects one Sent mailbox and preserves ambiguity evidence.
func ResolveSentMailbox(mailboxes []MailboxInfo) (string, error) {
	return resolveRoleMailbox(mailboxes, mailboxRoleSent, CodeIMAPSentMailboxNotFound)
}

// ResolveSentMailboxInfo is ResolveSentMailbox with the complete LIST entry;
// its WireName is always set.
func ResolveSentMailboxInfo(mailboxes []MailboxInfo) (MailboxInfo, error) {
	wireName, err := ResolveSentMailbox(mailboxes)
	if err != nil {
		return MailboxInfo{}, err
	}
	selected, _ := MailboxByWireName(mailboxes, wireName)
	selected.WireName = wireName
	return selected, nil
}

// MailboxByWireName returns the listed mailbox with exactly this server name.
func MailboxByWireName(mailboxes []MailboxInfo, wireName string) (MailboxInfo, bool) {
	for _, mailbox := range mailboxes {
		if mailboxWireName(mailbox) == wireName {
			return mailbox, true
		}
	}
	return MailboxInfo{}, false
}

// AccountMailboxPath returns the account-relative path that Mail's local store
// uses for a listed mailbox: without Gmail's "[Gmail]" parent, and the mailbox
// name alone if the server reported no path. It is nil for an unnamed entry.
func AccountMailboxPath(mailbox MailboxInfo) []string {
	path := append([]string(nil), mailbox.DisplayPath...)
	if len(path) > 1 && path[0] == "[Gmail]" {
		path = path[1:]
	}
	if len(path) > 0 {
		return path
	}
	if name := mailboxDisplayName(mailbox); name != "" {
		return []string{name}
	}
	return nil
}

// IsDraftsMailbox reports whether the server marks the mailbox as Drafts or,
// without that flag, whether its name is a known Drafts name.
func IsDraftsMailbox(mailbox MailboxInfo) bool {
	return hasMailboxFlag(mailbox, mailboxRoleFlags[mailboxRoleDrafts]) ||
		containsMailboxName(mailboxRoleFallbacks[mailboxRoleDrafts], mailbox)
}

// ResolveTrashMailbox selects one Trash mailbox and preserves ambiguity evidence.
func ResolveTrashMailbox(mailboxes []MailboxInfo) (string, error) {
	selected, err := resolveRoleMailbox(mailboxes, mailboxRoleTrash, CodeIMAPMailboxNotFound)
	if err != nil {
		return "", err
	}
	return rejectCanonicalMailboxCollision(mailboxes, selected)
}

func resolveRoleMailbox(mailboxes []MailboxInfo, role mailboxRole, missingCode string) (string, error) {
	flag := mailboxRoleFlags[role]
	flagged := matchingMailboxNames(mailboxes, func(mailbox MailboxInfo) bool {
		return hasMailboxFlag(mailbox, flag)
	})
	if len(flagged) > 0 {
		return chooseMailbox(flagged, string(role)+" special-use mailbox", missingCode)
	}
	fallback := matchingMailboxNames(mailboxes, func(mailbox MailboxInfo) bool {
		return containsMailboxName(mailboxRoleFallbacks[role], mailbox)
	})
	return chooseMailbox(fallback, string(role)+" mailbox name", missingCode)
}

func mailboxRoleForPath(path []string) (mailboxRole, bool) {
	if len(path) != 1 {
		return "", false
	}
	for _, role := range mailboxRoleOrder {
		aliases := mailboxRoleAliases[role]
		for _, alias := range aliases {
			if equalFoldedCanonicalMailboxName(path[0], alias) {
				return role, true
			}
		}
	}
	return "", false
}

func matchingMailboxNames(mailboxes []MailboxInfo, predicate func(MailboxInfo) bool) []string {
	var matches []string
	for _, mailbox := range mailboxes {
		if mailboxWireName(mailbox) != "" && predicate(mailbox) {
			matches = append(matches, mailboxWireName(mailbox))
		}
	}
	sort.Strings(matches)
	return matches
}

// legacyMailboxNames lists the wire names a legacy mailbox may carry for path.
// They are built once per resolution, not once per candidate.
func legacyMailboxNames(path []string) []string {
	names := []string{strings.Join(path, "/")}
	if len(path) > 1 {
		names = append(names, strings.Join(path, "."))
	}
	return names
}

func exactMailboxPathMatches(mailboxes []MailboxInfo, path []string) []string {
	legacyNames := legacyMailboxNames(path)
	return matchingMailboxNames(mailboxes, func(mailbox MailboxInfo) bool {
		if mailboxHasDisplayPath(mailbox, path, false) {
			return true
		}
		return mailboxLegacy(mailbox) && slices.Contains(legacyNames, mailboxWireName(mailbox))
	})
}

func canonicalMailboxPathMatches(mailboxes []MailboxInfo, path []string) []string {
	legacyNames := legacyMailboxNames(path)
	canonicalPath := make([]string, len(path))
	for index, segment := range path {
		canonicalPath[index] = norm.NFC.String(segment)
	}
	return matchingMailboxNames(mailboxes, func(mailbox MailboxInfo) bool {
		if mailboxHasDisplayPath(mailbox, canonicalPath, true) {
			return true
		}
		if !mailboxLegacy(mailbox) {
			return false
		}
		for _, name := range legacyNames {
			if equalFoldedCanonicalMailboxName(mailboxWireName(mailbox), name) {
				return true
			}
		}
		return false
	})
}

// mailboxHasDisplayPath compares path with the mailbox's display paths (see
// mailboxDisplayPaths) without copying them. A canonical comparison expects
// path already in NFC.
func mailboxHasDisplayPath(mailbox MailboxInfo, path []string, canonical bool) bool {
	var single [1]string
	display := mailbox.DisplayPath
	if len(display) == 0 {
		single[0] = mailboxDisplayName(mailbox)
		display = single[:]
	}
	// Direct calls keep single on the stack.
	if canonical {
		return equalCanonicalSegments(display, path) ||
			len(display) > 1 && display[0] == "[Gmail]" && equalCanonicalSegments(display[1:], path)
	}
	return equalMailboxPath(display, path) || len(display) > 1 && display[0] == "[Gmail]" && equalMailboxPath(display[1:], path)
}

// equalCanonicalSegments compares candidate segments in NFC with segments
// that are already in NFC.
func equalCanonicalSegments(candidate, canonical []string) bool {
	if len(candidate) != len(canonical) {
		return false
	}
	for index := range candidate {
		if norm.NFC.String(candidate[index]) != canonical[index] {
			return false
		}
	}
	return true
}

func resolveInboxMailbox(mailboxes []MailboxInfo) (string, error) {
	candidates := matchingMailboxNames(mailboxes, func(mailbox MailboxInfo) bool {
		return strings.EqualFold(mailboxWireName(mailbox), "INBOX")
	})
	if len(candidates) == 0 {
		return "INBOX", nil
	}
	for _, candidate := range candidates {
		if candidate == "INBOX" {
			return candidate, nil
		}
	}
	return chooseMailbox(candidates, "INBOX mailbox", CodeIMAPMailboxNotFound)
}

func chooseMailbox(candidates []string, source string, missingCode string) (string, error) {
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	if len(candidates) == 0 {
		return "", &TransportError{Code: missingCode, Message: "no " + source + " found on the IMAP server"}
	}
	return "", ambiguousMailboxError(candidates, source)
}

func ambiguousMailboxError(candidates []string, source string) error {
	evidence := strings.Join(candidates[:min(len(candidates), 10)], ", ")
	if len(candidates) > 10 {
		evidence += fmt.Sprintf(" (and %d more)", len(candidates)-10)
	}
	return &TransportError{
		Code: CodeIMAPAmbiguousMailbox,
		Message: fmt.Sprintf(
			"multiple %s candidates exist on the IMAP server: %s; resolve the conflicting mailbox identities before retrying",
			source, evidence,
		),
	}
}

func hasMailboxFlag(mailbox MailboxInfo, want string) bool {
	for _, flag := range mailbox.Flags {
		if strings.EqualFold(flag, want) {
			return true
		}
	}
	return false
}

func containsMailboxName(names []string, candidate MailboxInfo) bool {
	candidateName := norm.NFC.String(mailboxDisplayName(candidate))
	for _, name := range names {
		normalizedName := norm.NFC.String(name)
		if candidateName == normalizedName ||
			(mailboxLegacy(candidate) && strings.EqualFold(normalizedName, candidateName)) {
			return true
		}
	}
	return false
}

func mailboxWireName(mailbox MailboxInfo) string {
	if mailbox.WireName != "" {
		return mailbox.WireName
	}
	return mailbox.Name
}

func mailboxDisplayName(mailbox MailboxInfo) string {
	if mailbox.DisplayName != "" {
		return mailbox.DisplayName
	}
	return mailboxWireName(mailbox)
}

func mailboxLegacy(mailbox MailboxInfo) bool {
	return mailbox.WireName == "" && mailbox.DisplayName == "" &&
		len(mailbox.DisplayPath) == 0 && mailbox.Delimiter == "" && mailbox.Encoding == ""
}

func mailboxDisplayPaths(mailbox MailboxInfo) [][]string {
	path := append([]string(nil), mailbox.DisplayPath...)
	if len(path) == 0 {
		path = []string{mailboxDisplayName(mailbox)}
	}
	paths := [][]string{path}
	if len(path) > 1 && path[0] == "[Gmail]" {
		paths = append(paths, append([]string(nil), path[1:]...))
	}
	return paths
}

func equalMailboxPath(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func equalFoldedCanonicalMailboxName(left, right string) bool {
	return strings.EqualFold(norm.NFC.String(left), norm.NFC.String(right))
}

func mailboxLeaf(name string) string {
	separator := strings.LastIndexAny(name, "/.")
	if separator < 0 {
		return name
	}
	return name[separator+1:]
}

func invalidMailboxPath(path []string) bool {
	return slices.Contains(path, "")
}
