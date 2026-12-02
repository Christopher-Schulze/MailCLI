//go:build cgo

package mailstore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

const linuxThreadCursorVersion = 4

type mirrorThreadNode struct {
	key  LinuxMirrorMessageKey
	date sql.NullInt64
}

func (gateway *LinuxReadGateway) MessageThread(ctx context.Context, request mail.MessageThreadRequest) (_ mail.MessageThread, resultErr error) {
	thread := mail.MessageThread{Ref: request.Ref, Messages: []mail.MessageSummary{}}
	if request.Limit < 1 || request.Limit > mail.MaximumPageLimit {
		return thread, &mail.ValidationError{Message: "limit must be between 1 and 200"}
	}
	if mailref.IsServerRef(request.Ref) {
		return thread, mirrorInvalidReference("thread membership requires a local Linux message reference")
	}
	target, err := gateway.readTarget(ctx, request.Ref)
	if err != nil {
		return thread, err
	}
	transaction, err := gateway.store.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return thread, classifyMirrorError(err)
	}
	defer func() {
		if err := transaction.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			resultErr = errors.Join(resultErr, classifyMirrorError(err))
		}
	}()
	expectedMessageID := target.member.Header.MessageID
	target.member, err = gateway.store.readMembership(ctx, transaction, target.member.Key)
	if err != nil {
		return thread, mirrorReadSourceError(err)
	}
	if expectedMessageID != "" && target.member.Header.MessageID != expectedMessageID {
		return thread, mirrorStaleReference()
	}
	seed, _ := mail.ThreadIdentity(string(target.member.Header.Headers))
	if seed == "" || target.member.Header.HeaderPartial {
		return gateway.singleMessageThread(target, request)
	}
	root, members, err := readMirrorThreadMembers(ctx, transaction, seed, target.member.Key)
	if err != nil {
		return thread, err
	}
	if len(members) < 2 {
		return gateway.singleMessageThread(target, request)
	}
	if err := ctx.Err(); err != nil {
		return thread, err
	}
	identity := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s\x00%s\x00%x", gateway.identity.StoreID,
		gateway.identity.ReferenceEpoch, target.profile.ID, root.id, root.headerDigest))
	thread.ConversationID = int64(binary.BigEndian.Uint64(identity[:8]) >> 1)
	if thread.ConversationID == 0 {
		thread.ConversationID = 1
	}
	scopeBytes := sha256.Sum256(fmt.Appendf(nil, "%x\x00%s", identity, request.Ref))
	scope := hex.EncodeToString(scopeBytes[:])
	cursor, err := gateway.decodeReadCursor(threadCursorPrefix, request.Cursor, scope, linuxThreadCursorVersion, threadCursorDateNull|threadCursorOlder)
	if err != nil {
		return thread, err
	}
	if request.Limit == 1 && cursor == nil {
		pos := slices.IndexFunc(members, func(n mirrorThreadNode) bool { return n.key == target.member.Key })
		if pos < 0 {
			return thread, mirrorStaleReference()
		}
		var older, newer bool
		for _, node := range members {
			cmp := compareMirrorThreadNodes(node, members[pos])
			older = older || cmp < 0
			newer = newer || cmp > 0
			if older && newer {
				break
			}
		}
		return gateway.readThreadPage(ctx, transaction, thread, members[pos:pos+1], older, newer, scope)
	}
	slices.SortFunc(members, compareMirrorThreadNodes)
	start, end := mirrorThreadPageRange(members, target.member.Key, cursor, request.Limit)
	return gateway.readThreadPage(ctx, transaction, thread, members[start:end], start > 0, end < len(members), scope)
}

func (gateway *LinuxReadGateway) singleMessageThread(target mirrorReadTarget, request mail.MessageThreadRequest) (mail.MessageThread, error) {
	if request.Cursor != "" {
		return mail.MessageThread{}, &mail.ValidationError{Code: "invalid_cursor", Message: "this message has no verified thread continuation"}
	}
	summary, err := gateway.targetSummary(target)
	if err != nil {
		return mail.MessageThread{}, err
	}
	return mail.MessageThread{Ref: request.Ref, Messages: []mail.MessageSummary{summary}}, nil
}

type mirrorThreadGroup struct {
	id             string
	parent         string
	headerDigest   [sha256.Size]byte
	members        []mirrorThreadNode
	source         string
	objectProofs   map[string]bool
	verifiedSource bool
	unlinked       bool
	conflict       bool
}

func (group *mirrorThreadGroup) add(node mirrorThreadNode, parent, object, source string, verified bool, headers []byte) {
	if group.conflict {
		return
	}
	digest := sha256.Sum256(headers)
	if len(group.members) == 0 {
		group.parent, group.headerDigest = parent, digest
	}
	if parent != group.parent || digest != group.headerDigest || source != "" && group.source != "" && source != group.source {
		group.conflict, group.members = true, nil
		return
	}
	if source != "" {
		group.source = source
	}
	group.verifiedSource = group.verifiedSource || verified
	if object != "" {
		if group.objectProofs == nil {
			group.objectProofs = make(map[string]bool)
		}
		group.objectProofs[object] = group.objectProofs[object] || verified
	} else if !verified {
		group.unlinked = true
	}
	group.members = append(group.members, node)
}

func (group *mirrorThreadGroup) usable() bool {
	if group == nil || group.conflict {
		return false
	}
	if len(group.members) == 1 {
		return true
	}
	if group.unlinked {
		return false
	}
	if !group.verifiedSource {
		return len(group.objectProofs) == 1
	}
	for _, sharesSource := range group.objectProofs {
		if !sharesSource {
			return false
		}
	}
	return true
}

func mirrorHeaderThreadIdentity(headers []byte) string {
	identity, _ := mail.ThreadIdentity(string(headers))
	return identity
}

func mirrorHeaderThreadParent(headers []byte) string {
	_, parent := mail.ThreadIdentity(string(headers))
	return parent
}

const mirrorThreadMembershipScope = " FROM mirror_memberships m "
const mirrorThreadMailboxJoin = `
JOIN mirror_mailboxes b
  ON b.account_id = m.account_id AND b.id = m.mailbox_id AND b.uid_validity = m.uid_validity
`
const mirrorThreadMembershipFilter = `
WHERE m.account_id = ? AND m.present = 1 AND m.header_partial = 0 AND m.message_id <> ''
AND b.selectable = 1 AND b.catalog_state = 'listed'
`

const mirrorThreadGroupColumns = `SELECT m.mailbox_id, m.uid_validity, m.uid, m.internal_date,
COALESCE(m.provider_object_id, ''), COALESCE(s.sha256, ''), COALESCE(s.health = 'verified', 0), m.headers
`
const mirrorThreadGroupJoin = mirrorThreadMailboxJoin + `LEFT JOIN mirror_sources s
  ON s.account_id = m.account_id AND s.sha256 = m.source_hash
` + mirrorThreadMembershipFilter
const mirrorThreadGroupRows = mirrorThreadGroupColumns + mirrorThreadMembershipScope + mirrorThreadGroupJoin
const mirrorThreadGroupSeek = mirrorThreadGroupColumns + mirrorThreadMembershipScope +
	"INDEXED BY mirror_memberships_thread_identity " + mirrorThreadGroupJoin + " AND " + mirrorThreadIdentityFunction + "(m.headers) = ?"

// The traversal already tracks visited identities, including repeated memberships.
const mirrorThreadChildrenSeek = `SELECT ` + mirrorThreadIdentityFunction + `(m.headers) ` +
	mirrorThreadMembershipScope + "INDEXED BY mirror_memberships_thread_parent " + mirrorThreadMailboxJoin +
	mirrorThreadMembershipFilter + " AND " + mirrorThreadParentFunction + "(m.headers) = ?"

func scanMirrorThreadGroups(rows *sql.Rows, account string, groups map[string]*mirrorThreadGroup) (resultErr error) {
	defer func() { resultErr = errors.Join(resultErr, classifyMirrorError(rows.Close())) }()
	for rows.Next() {
		node := mirrorThreadNode{key: LinuxMirrorMessageKey{AccountID: account}}
		var object, source string
		var verified bool
		var headers []byte
		if err := rows.Scan(&node.key.MailboxID, &node.key.UIDValidity, &node.key.UID, &node.date,
			&object, &source, &verified, &headers); err != nil {
			return err
		}
		id, parent := mail.ThreadIdentity(string(headers))
		if id == "" {
			continue
		}
		group := groups[id]
		if group == nil {
			group = &mirrorThreadGroup{id: id}
			groups[id] = group
		}
		group.add(node, parent, object, source, verified, headers)
	}
	return classifyMirrorError(rows.Err())
}

func readMirrorThreadChildren(ctx context.Context, statement *sql.Stmt, account, parent string) (_ []string, resultErr error) {
	rows, err := statement.QueryContext(ctx, account, parent)
	if err != nil {
		return nil, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, classifyMirrorError(rows.Close())) }()
	var children []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != "" {
			children = append(children, id)
		}
	}
	return children, classifyMirrorError(rows.Err())
}

func readMirrorThreadMembers(ctx context.Context, transaction *sql.Tx, seed string,
	expected LinuxMirrorMessageKey) (_ *mirrorThreadGroup, _ []mirrorThreadNode, resultErr error) {
	var version int
	if err := transaction.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return nil, nil, classifyMirrorError(err)
	}
	indexed := version >= mirrorThreadSchemaVersion
	groups := make(map[string]*mirrorThreadGroup)
	var legacyChildren map[string][]string
	var identities, descendants *sql.Stmt
	if indexed {
		var err error
		identities, err = transaction.PrepareContext(ctx, mirrorThreadGroupSeek)
		if err != nil {
			return nil, nil, classifyMirrorError(err)
		}
		defer func() { resultErr = errors.Join(resultErr, classifyMirrorError(identities.Close())) }()
		descendants, err = transaction.PrepareContext(ctx, mirrorThreadChildrenSeek)
		if err != nil {
			return nil, nil, classifyMirrorError(err)
		}
		defer func() { resultErr = errors.Join(resultErr, classifyMirrorError(descendants.Close())) }()
	} else {
		rows, err := transaction.QueryContext(ctx, mirrorThreadGroupRows, expected.AccountID)
		if err != nil {
			return nil, nil, classifyMirrorError(err)
		}
		if err := scanMirrorThreadGroups(rows, expected.AccountID, groups); err != nil {
			return nil, nil, err
		}
		legacyChildren = make(map[string][]string)
		for id, group := range groups {
			if group.parent != "" {
				legacyChildren[group.parent] = append(legacyChildren[group.parent], id)
			}
		}
	}
	lookup := func(id string) (*mirrorThreadGroup, error) {
		group, found := groups[id]
		if found || !indexed {
			return group, nil
		}
		rows, err := identities.QueryContext(ctx, expected.AccountID, id)
		if err != nil {
			return nil, classifyMirrorError(err)
		}
		if err := scanMirrorThreadGroups(rows, expected.AccountID, groups); err != nil {
			return nil, err
		}
		group = groups[id]
		groups[id] = group
		return group, nil
	}
	root, err := lookup(seed)
	if err != nil || !root.usable() || !slices.ContainsFunc(root.members, func(node mirrorThreadNode) bool { return node.key == expected }) {
		return nil, nil, err
	}
	seen := make(map[string]bool)
	for root.parent != "" {
		seen[root.id] = true
		if seen[root.parent] {
			return nil, nil, nil
		}
		parent, err := lookup(root.parent)
		if err != nil {
			return nil, nil, err
		}
		if !parent.usable() {
			break
		}
		root = parent
	}
	clear(seen)
	seen[root.id] = true
	queue := []string{root.id}
	members := slices.Clone(root.members)
	for index := 0; index < len(queue); index++ {
		parent := queue[index]
		children := legacyChildren[parent]
		if indexed {
			children, err = readMirrorThreadChildren(ctx, descendants, expected.AccountID, parent)
			if err != nil {
				return nil, nil, err
			}
		}
		for _, id := range children {
			if seen[id] {
				continue
			}
			seen[id] = true
			child, err := lookup(id)
			if err != nil {
				return nil, nil, err
			}
			if !child.usable() || child.parent != parent {
				continue
			}
			queue = append(queue, id)
			members = append(members, child.members...)
		}
	}
	return root, members, nil
}

func compareMirrorThreadNodes(left, right mirrorThreadNode) int {
	if left.date.Valid != right.date.Valid {
		if left.date.Valid {
			return 1
		}
		return -1
	}
	if order := cmp.Compare(left.date.Int64, right.date.Int64); order != 0 {
		return order
	}
	if order := cmp.Compare(left.key.MailboxID, right.key.MailboxID); order != 0 {
		return order
	}
	return cmp.Compare(left.key.UID, right.key.UID)
}

func mirrorThreadPageRange(members []mirrorThreadNode, seed LinuxMirrorMessageKey, cursor *mailref.CompactPayload, limit int) (int, int) {
	if cursor == nil {
		index := slices.IndexFunc(members, func(node mirrorThreadNode) bool { return node.key == seed })
		if index < 0 {
			return 0, 0
		}
		end := min(len(members), index+1+limit/2)
		start := max(0, end-limit)
		return start, min(len(members), start+limit)
	}
	pivot := mirrorThreadNode{key: LinuxMirrorMessageKey{MailboxID: cursor.RowID, UID: cursor.ExpectedIMAPUID},
		date: sql.NullInt64{Int64: cursor.DateReceived, Valid: cursor.Flags&threadCursorDateNull == 0}}
	if cursor.Flags&threadCursorOlder != 0 {
		end := sort.Search(len(members), func(index int) bool { return compareMirrorThreadNodes(members[index], pivot) >= 0 })
		return max(0, end-limit), end
	}
	start := sort.Search(len(members), func(index int) bool { return compareMirrorThreadNodes(members[index], pivot) > 0 })
	return start, min(len(members), start+limit)
}

func (gateway *LinuxReadGateway) readThreadPage(ctx context.Context, transaction *sql.Tx, thread mail.MessageThread,
	members []mirrorThreadNode, older, newer bool, scope string) (_ mail.MessageThread, resultErr error) {
	if len(members) == 0 {
		return thread, &mail.ValidationError{Code: "invalid_cursor", Message: "the thread cursor no longer identifies a page"}
	}
	// Keep the verified page order. One indexed join loads both the headers
	// and reference path under the same transaction used to prove membership.
	keys := make([][3]int64, 0, len(members))
	for _, node := range members {
		keys = append(keys, [3]int64{node.key.MailboxID, int64(node.key.UIDValidity), int64(node.key.UID)})
	}
	selected, err := json.Marshal(keys)
	if err != nil {
		return thread, err
	}
	rows, err := transaction.QueryContext(ctx, `SELECT `+mirrorReadRowColumns+", "+gateway.store.attachmentCountSQL()+`, b.server_name, b.display_path
FROM json_each(?) j
JOIN mirror_mailboxes b ON b.account_id = ? AND b.id = json_extract(j.value, '$[0]') AND b.uid_validity = json_extract(j.value, '$[1]') AND b.catalog_state = 'listed'
JOIN mirror_memberships m ON m.account_id = b.account_id AND m.mailbox_id = b.id AND m.uid_validity = b.uid_validity AND m.uid = json_extract(j.value, '$[2]') AND m.present = 1
ORDER BY j.key`, string(selected), members[0].key.AccountID)
	if err != nil {
		return thread, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, classifyMirrorError(rows.Close())) }()
	var first, last LinuxMirrorMembership
	for rows.Next() {
		var box LinuxMirrorMailbox
		var path string
		row, err := readMirrorRow(rows, &box.ServerName, &path)
		if err != nil {
			return mail.MessageThread{}, classifyMirrorError(err)
		}
		box.AccountID, box.ID, box.UIDValidity = row.Key.AccountID, row.Key.MailboxID, row.Key.UIDValidity
		if err := json.Unmarshal([]byte(path), &box.DisplayPath); err != nil {
			return mail.MessageThread{}, err
		}
		summary, err := gateway.memberSummary(box, row)
		if err != nil {
			return mail.MessageThread{}, err
		}
		summary.ConversationID = thread.ConversationID
		if len(thread.Messages) == 0 {
			first = row
		}
		thread.Messages = append(thread.Messages, summary)
		last = row
	}
	if err := rows.Err(); err != nil {
		return mail.MessageThread{}, classifyMirrorError(err)
	}
	if len(thread.Messages) != len(keys) {
		return mail.MessageThread{}, mirrorStaleReference()
	}
	if older {
		thread.PrevCursor, err = gateway.makeReadCursor(threadCursorPrefix, scope, linuxThreadCursorVersion, first, threadCursorOlder)
		if err != nil {
			return mail.MessageThread{}, err
		}
	}
	if newer {
		thread.NextCursor, err = gateway.makeReadCursor(threadCursorPrefix, scope, linuxThreadCursorVersion, last, 0)
		if err != nil {
			return mail.MessageThread{}, err
		}
	}
	thread.Truncated = thread.PrevCursor != "" || thread.NextCursor != ""
	return thread, nil
}
