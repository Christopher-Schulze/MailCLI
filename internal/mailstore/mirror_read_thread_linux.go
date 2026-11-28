//go:build cgo

package mailstore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

const linuxThreadCursorVersion = 3

type mirrorThreadNode struct {
	key    LinuxMirrorMessageKey
	date   sql.NullInt64
	parent string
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
			resultErr = errors.Join(resultErr, err)
		}
	}()
	target.member, err = readMirrorMembership(ctx, transaction, target.member.Key)
	if err != nil {
		return thread, mirrorReadSourceError(err)
	}
	seed, _ := mail.ThreadIdentity(string(target.member.Header.Headers))
	if seed == "" || target.member.Header.HeaderPartial {
		return gateway.singleMessageThread(target, request)
	}
	nodes, err := readMirrorThreadNodes(ctx, transaction, target.profile.ID)
	if err != nil {
		return thread, err
	}
	root, members := mirrorThreadMembers(nodes, seed, target.member.Key)
	if len(members) < 2 {
		return gateway.singleMessageThread(target, request)
	}
	if err := ctx.Err(); err != nil {
		return thread, err
	}
	slices.SortFunc(members, compareMirrorThreadNodes)
	rootKey := nodes[root].key
	identity := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d\x00%d\x00%d", gateway.identity.ReferenceEpoch,
		rootKey.AccountID, rootKey.MailboxID, rootKey.UIDValidity, rootKey.UID))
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
	start, end := mirrorThreadPageRange(members, target.member.Key, cursor, request.Limit)
	return gateway.readThreadPage(ctx, transaction, thread, members, start, end, scope)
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

func readMirrorThreadNodes(ctx context.Context, transaction *sql.Tx, accountID string) (_ map[string]mirrorThreadNode, resultErr error) {
	rows, err := transaction.QueryContext(ctx, `SELECT m.mailbox_id, m.uid_validity, m.uid, m.internal_date, m.headers
FROM mirror_memberships m JOIN mirror_mailboxes b ON b.account_id = m.account_id AND b.id = m.mailbox_id AND b.uid_validity = m.uid_validity
WHERE m.account_id = ? AND m.present = 1 AND b.selectable = 1 AND b.catalog_state = 'listed'
AND m.message_id <> '' AND m.header_partial = 0`, accountID)
	if err != nil {
		return nil, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	nodes := make(map[string]mirrorThreadNode)
	for rows.Next() {
		node := mirrorThreadNode{key: LinuxMirrorMessageKey{AccountID: accountID}}
		var headers []byte
		if err := rows.Scan(&node.key.MailboxID, &node.key.UIDValidity, &node.key.UID, &node.date, &headers); err != nil {
			return nil, err
		}
		identity, parent := mail.ThreadIdentity(string(headers))
		if identity == "" {
			continue
		}
		node.parent = parent
		if _, exists := nodes[identity]; exists {
			// An ambiguous identity is kept as an unusable node so a third
			// occurrence cannot make it unique again.
			node = mirrorThreadNode{}
		}
		nodes[identity] = node
	}
	return nodes, classifyMirrorError(rows.Err())
}

func mirrorThreadMembers(nodes map[string]mirrorThreadNode, seed string, expected LinuxMirrorMessageKey) (string, []mirrorThreadNode) {
	if nodes[seed].key != expected {
		return "", nil
	}
	root := seed
	ancestors := make(map[string]bool)
	for {
		if ancestors[root] {
			return "", nil
		}
		ancestors[root] = true
		parent := nodes[root].parent
		if nodes[parent].key.UID == 0 {
			break
		}
		root = parent
	}
	children := make(map[string][]string)
	for id, node := range nodes {
		if node.key.UID != 0 && nodes[node.parent].key.UID != 0 {
			children[node.parent] = append(children[node.parent], id)
		}
	}
	queue := []string{root}
	members := []mirrorThreadNode{nodes[root]}
	for cursor := 0; cursor < len(queue); cursor++ {
		for _, child := range children[queue[cursor]] {
			queue = append(queue, child)
			members = append(members, nodes[child])
		}
	}
	return root, members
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
	members []mirrorThreadNode, start, end int, scope string) (mail.MessageThread, error) {
	if start == end {
		return thread, &mail.ValidationError{Code: "invalid_cursor", Message: "the thread cursor no longer identifies a page"}
	}
	var first, last LinuxMirrorMembership
	for index, item := range members[start:end] {
		row, err := readMirrorMembership(ctx, transaction, item.key)
		if err != nil {
			return mail.MessageThread{}, mirrorReadSourceError(err)
		}
		box, err := scanMirrorMailbox(transaction.QueryRowContext(ctx, `SELECT `+mirrorMailboxColumns+`
FROM mirror_mailboxes WHERE account_id = ? AND id = ? AND uid_validity = ? AND catalog_state = 'listed'`, item.key.AccountID, item.key.MailboxID, item.key.UIDValidity))
		if errors.Is(err, sql.ErrNoRows) {
			return mail.MessageThread{}, mirrorStaleReference()
		}
		if err != nil {
			return mail.MessageThread{}, err
		}
		summary, err := gateway.memberSummary(box, row)
		if err != nil {
			return mail.MessageThread{}, err
		}
		thread.Messages = append(thread.Messages, summary)
		if index == 0 {
			first = row
		}
		last = row
	}
	var err error
	if start > 0 {
		thread.PrevCursor, err = gateway.makeReadCursor(threadCursorPrefix, scope, linuxThreadCursorVersion, first, threadCursorOlder)
		if err != nil {
			return mail.MessageThread{}, err
		}
	}
	if end < len(members) {
		thread.NextCursor, err = gateway.makeReadCursor(threadCursorPrefix, scope, linuxThreadCursorVersion, last, 0)
		if err != nil {
			return mail.MessageThread{}, err
		}
	}
	thread.Truncated = thread.PrevCursor != "" || thread.NextCursor != ""
	return thread, nil
}
