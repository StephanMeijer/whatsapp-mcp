// SPDX-License-Identifier: MPL-2.0

// Package store archives chats and messages so the MCP tools can list and
// search them. WhatsApp offers no history API, so this archive is the only
// source of past messages.
package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/StephanMeijer/whatsapp-mcp/internal/db"
)

const (
	DefaultLimit = 50
	MaxLimit     = 500
	insertBatch  = 500
)

// Store reads and writes the archive.
type Store struct {
	db     *gorm.DB
	search searcher
}

// models is every table the store owns; tests drop them by this list.
var models = []any{&Chat{}, &Message{}, &Call{}, &Receipt{}, &PollVote{}}

// searcher is the one dialect-specific part of the store: GORM has no
// abstraction over SQLite FTS5 and Postgres full-text search.
type searcher interface {
	// setup creates the search index. It runs after AutoMigrate and must be idempotent.
	setup(tx *gorm.DB) error
	// apply restricts tx to messages matching query, ordered by relevance.
	apply(tx *gorm.DB, query string) *gorm.DB
}

// New migrates the schema and returns a Store.
func New(ctx context.Context, d *db.DB) (*Store, error) {
	var s searcher
	switch d.Dialect {
	case db.SQLite:
		s = sqliteSearch{}
	case db.Postgres:
		s = postgresSearch{}
	default:
		return nil, fmt.Errorf("store: unsupported dialect %q", d.Dialect)
	}

	g := d.Gorm.WithContext(ctx)
	if err := g.AutoMigrate(models...); err != nil {
		return nil, fmt.Errorf("store: migrate: %w", err)
	}
	if err := s.setup(g); err != nil {
		return nil, fmt.Errorf("store: set up search: %w", err)
	}
	if err := dropRowsOfDeleted(g); err != nil {
		return nil, fmt.Errorf("store: drop receipts and votes of deleted messages: %w", err)
	}
	return &Store{db: d.Gorm, search: s}, nil
}

// dropRowsOfDeleted removes receipts and poll votes of deleted messages.
// Deletions now take them along, but archives from before that kept them;
// once those are gone this finds nothing, so it is safe on every start.
func dropRowsOfDeleted(tx *gorm.DB) error {
	deleted := func() *gorm.DB {
		return tx.Model(&Message{}).Select("chat_jid, message_id").Where("deleted = ?", true)
	}
	if err := tx.Where("(chat_jid, message_id) IN (?)", deleted()).Delete(&Receipt{}).Error; err != nil {
		return err
	}
	return tx.Where("(chat_jid, poll_id) IN (?)", deleted()).Delete(&PollVote{}).Error
}

// Save records chats and messages. Messages already stored are left alone, so
// replaying a history sync is harmless. A chat's name is only overwritten by a
// non-empty name, and its LastMessageAt only moves forward.
func (s *Store) Save(ctx context.Context, chats []Chat, msgs []Message) error {
	byJID := make(map[string]*Chat, len(chats))
	order := make([]string, 0, len(chats))
	upsert := func(c Chat) {
		existing, ok := byJID[c.JID]
		if !ok {
			byJID[c.JID] = &c
			order = append(order, c.JID)
			return
		}
		if c.Name != "" {
			existing.Name = c.Name
		}
		existing.LastMessageAt = max(existing.LastMessageAt, c.LastMessageAt)
	}
	for _, c := range chats {
		c.Name = stripNUL(c.Name)
		upsert(c)
	}
	for _, m := range msgs {
		upsert(Chat{JID: m.ChatJID, LastMessageAt: m.Timestamp})
	}
	merged := make([]Chat, 0, len(order))
	for _, jid := range order {
		merged = append(merged, *byJID[jid])
	}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if len(merged) > 0 {
			err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "jid"}},
				DoUpdates: clause.Assignments(map[string]any{
					"name": gorm.Expr("CASE WHEN excluded.name <> '' THEN excluded.name ELSE chats.name END"),
					"last_message_at": gorm.Expr(
						"CASE WHEN excluded.last_message_at > chats.last_message_at " +
							"THEN excluded.last_message_at ELSE chats.last_message_at END"),
				}),
			}).CreateInBatches(merged, insertBatch).Error
			if err != nil {
				return fmt.Errorf("save chats: %w", err)
			}
		}
		if len(msgs) > 0 {
			rows := make([]Message, len(msgs))
			copy(rows, msgs)
			for i := range rows {
				rows[i].Seq = 0
				rows[i].Text = stripNUL(rows[i].Text)
			}
			// An already archived message is left as it is, except that a
			// replay may supply the media reference it was archived without.
			// An edited text message is not given one: the replay holds its
			// pre-edit text.
			err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "chat_jid"}, {Name: "message_id"}},
				DoUpdates: clause.Assignments(map[string]any{
					// An absent ref may be stored as NULL or as an empty blob.
					"media_ref": gorm.Expr("CASE WHEN messages.deleted THEN messages.media_ref " +
						"WHEN messages.media_type = '' AND messages.edited_at > 0 THEN messages.media_ref " +
						"WHEN messages.media_ref IS NULL OR length(messages.media_ref) = 0 THEN excluded.media_ref " +
						"ELSE messages.media_ref END"),
				}),
			}).CreateInBatches(rows, insertBatch).Error
			if err != nil {
				return fmt.Errorf("save messages: %w", err)
			}
		}
		return nil
	})
}

// stripNUL removes U+0000, which WhatsApp text may hold and a Postgres text column refuses.
func stripNUL(s string) string { return strings.ReplaceAll(s, "\x00", "") }

// RenameChats sets the names of chats that already exist, keyed by JID. Unknown
// JIDs are ignored, so a whole address book can be passed without creating a
// chat per contact. It returns the number of chats whose name changed.
func (s *Store) RenameChats(ctx context.Context, names map[string]string) (int64, error) {
	var changed int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for jid, name := range names {
			name = stripNUL(name)
			if name == "" {
				continue
			}
			res := tx.Model(&Chat{}).Where("jid = ? AND name <> ?", jid, name).Update("name", name)
			if res.Error != nil {
				return fmt.Errorf("rename chat %s: %w", jid, res.Error)
			}
			changed += res.RowsAffected
		}
		return nil
	})
	return changed, err
}

// LIDJIDs returns the distinct @lid JIDs used anywhere MergeJIDs renames
// one: as chat, sender, poll chat, poll voter, caller or receipt participant. They are
// the candidates for merging once their phone number is known.
func (s *Store) LIDJIDs(ctx context.Context) ([]string, error) {
	var jids []string
	err := s.db.WithContext(ctx).Raw(
		`SELECT jid FROM chats WHERE jid LIKE '%@lid'
		 UNION
		 SELECT DISTINCT sender_jid FROM messages WHERE sender_jid LIKE '%@lid'
		 UNION
		 SELECT DISTINCT chat_jid FROM poll_votes WHERE chat_jid LIKE '%@lid'
		 UNION
		 SELECT DISTINCT voter_jid FROM poll_votes WHERE voter_jid LIKE '%@lid'
		 UNION
		 SELECT DISTINCT caller_jid FROM calls WHERE caller_jid LIKE '%@lid'
		 UNION
		 SELECT DISTINCT chat_jid FROM calls WHERE chat_jid LIKE '%@lid'
		 UNION
		 SELECT DISTINCT participant_jid FROM receipts WHERE participant_jid LIKE '%@lid'`,
	).Scan(&jids).Error
	return jids, err
}

// MergeJIDs moves everything archived under each old JID to its new JID:
// senders and receipt participants are rewritten, messages and their
// receipts move to the new chat (dropping copies the new chat already has),
// and the chat rows are merged, keeping the new chat's
// name when it has one and the later LastMessageAt. It returns how many old
// JIDs had anything to move, so a second run returns 0.
func (s *Store) MergeJIDs(ctx context.Context, renames map[string]string) (int, error) {
	merged := 0
	for oldJID, newJID := range renames {
		if oldJID == newJID || newJID == "" {
			continue
		}
		var changed bool
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var err error
			changed, err = mergeJID(tx, oldJID, newJID)
			return err
		})
		if err != nil {
			return merged, fmt.Errorf("merge %s into %s: %w", oldJID, newJID, err)
		}
		if changed {
			merged++
		}
	}
	return merged, nil
}

func mergeJID(tx *gorm.DB, oldJID, newJID string) (bool, error) {
	var affected int64
	count := func(res *gorm.DB) error {
		affected += res.RowsAffected
		return res.Error
	}
	if err := count(tx.Model(&Message{}).Where("sender_jid = ?", oldJID).Update("sender_jid", newJID)); err != nil {
		return false, err
	}

	// Receipts follow their messages, so they are handled around the message
	// moves: those of dropped duplicates go first, the rest move with the chat.
	copies := func() *gorm.DB {
		return tx.Model(&Message{}).Select("message_id").Where("chat_jid = ?", newJID)
	}
	if err := count(tx.Where("chat_jid = ? AND message_id IN (?)", oldJID, copies()).Delete(&Receipt{})); err != nil {
		return false, err
	}
	if err := count(tx.Where("chat_jid = ? AND message_id IN (?)", oldJID, copies()).Delete(&Message{})); err != nil {
		return false, err
	}
	if err := count(tx.Model(&Message{}).Where("chat_jid = ?", oldJID).Update("chat_jid", newJID)); err != nil {
		return false, err
	}
	if err := count(tx.Model(&Receipt{}).Where("chat_jid = ?", oldJID).Update("chat_jid", newJID)); err != nil {
		return false, err
	}

	// creator_wire stays: a reject must go to the address WhatsApp used.
	if err := count(tx.Model(&Call{}).Where("caller_jid = ?", oldJID).Update("caller_jid", newJID)); err != nil {
		return false, err
	}
	if err := count(tx.Model(&Call{}).Where("chat_jid = ?", oldJID).Update("chat_jid", newJID)); err != nil {
		return false, err
	}

	n, err := mergeParticipant(tx, oldJID, newJID)
	if err != nil {
		return false, err
	}
	affected += n

	n, err = mergePollVotes(tx, oldJID, newJID)
	if err != nil {
		return false, err
	}
	affected += n

	n, err = mergeChat(tx, oldJID, newJID)
	if err != nil {
		return false, err
	}
	affected += n
	return affected > 0, nil
}

// mergeChat folds the oldJID chat into the newJID chat, keeping the target's
// name and the stronger of each flag. It returns 1 when an old chat existed.
func mergeChat(tx *gorm.DB, oldJID, newJID string) (int64, error) {
	var old Chat
	res := tx.Where("jid = ?", oldJID).Limit(1).Find(&old)
	if res.Error != nil || res.RowsAffected == 0 {
		return 0, res.Error
	}
	var target Chat
	if err := tx.Where("jid = ?", newJID).Limit(1).Find(&target).Error; err != nil {
		return 0, err
	}
	target.JID = newJID
	if target.Name == "" {
		target.Name = old.Name
	}
	target.LastMessageAt = max(target.LastMessageAt, old.LastMessageAt)
	target.Archived = target.Archived || old.Archived
	target.Pinned = target.Pinned || old.Pinned
	if target.MutedUntil < 0 || old.MutedUntil < 0 {
		target.MutedUntil = -1 // forever beats any date
	} else {
		target.MutedUntil = max(target.MutedUntil, old.MutedUntil)
	}
	if target.DisappearingSeconds == 0 {
		target.DisappearingSeconds = old.DisappearingSeconds
	}
	if err := tx.Save(&target).Error; err != nil {
		return 0, err
	}
	if err := tx.Delete(&Chat{}, "jid = ?", oldJID).Error; err != nil {
		return 0, err
	}
	return 1, nil
}

// mergeParticipant renames oldJID to newJID as a receipt participant. When the
// message already has a receipt from newJID, the two are combined, keeping
// the later time in each column. It returns the number of rows renamed.
func mergeParticipant(tx *gorm.DB, oldJID, newJID string) (int64, error) {
	var rows []Receipt
	if err := tx.Where("participant_jid = ?", oldJID).Find(&rows).Error; err != nil {
		return 0, err
	}
	later := func(column string) string {
		return fmt.Sprintf("CASE WHEN excluded.%[1]s > receipts.%[1]s THEN excluded.%[1]s ELSE receipts.%[1]s END", column)
	}
	for _, r := range rows {
		moved := r
		moved.ParticipantJID = newJID
		err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "chat_jid"}, {Name: "message_id"}, {Name: "participant_jid"}},
			DoUpdates: clause.Assignments(map[string]any{
				"delivered_at": gorm.Expr(later("delivered_at")),
				"read_at":      gorm.Expr(later("read_at")),
				"played_at":    gorm.Expr(later("played_at")),
			}),
		}).Create(&moved).Error
		if err != nil {
			return 0, err
		}
	}
	if len(rows) == 0 {
		return 0, nil
	}
	res := tx.Where("participant_jid = ?", oldJID).Delete(&Receipt{})
	return res.RowsAffected, res.Error
}

// ListChats returns chats, pinned first, then by most recent activity, never
// the status updates chat. A non-empty query filters on name or JID,
// case-insensitively.
func (s *Store) ListChats(ctx context.Context, query string, archived ArchiveFilter, limit int) ([]Chat, error) {
	tx := s.db.WithContext(ctx).Model(&Chat{}).Where("jid <> ?", StatusChat)
	switch archived {
	case ExcludeArchived:
		tx = tx.Where("archived = ?", false)
	case OnlyArchived:
		tx = tx.Where("archived = ?", true)
	}
	tx = tx.Order("pinned DESC").Order("last_message_at DESC").Order("jid")
	limit = clampLimit(limit)
	if query == "" {
		tx = tx.Limit(limit)
	}
	var chats []Chat
	if err := tx.Find(&chats).Error; err != nil {
		return nil, err
	}
	if query == "" {
		return chats, nil
	}
	// Filter in Go: SQLite's LOWER() folds only ASCII, so "école" would miss "École".
	q := strings.ToLower(query)
	chats = slices.DeleteFunc(chats, func(c Chat) bool {
		return !strings.Contains(strings.ToLower(c.Name), q) && !strings.Contains(strings.ToLower(c.JID), q)
	})
	return chats[:min(len(chats), limit)], nil
}

// ListMessages returns a chat's messages, newest first. A non-zero before
// returns only messages sent strictly before that time, for paging.
func (s *Store) ListMessages(ctx context.Context, chatJID string, before time.Time, limit int) ([]Message, error) {
	tx := s.db.WithContext(ctx).Where("chat_jid = ? AND deleted = ?", chatJID, false)
	if !before.IsZero() {
		tx = tx.Where("timestamp < ?", before.Unix())
	}
	var msgs []Message
	err := tx.Order("timestamp DESC").Order("seq DESC").Limit(clampLimit(limit)).Find(&msgs).Error
	return msgs, err
}

// ListMessagesBefore returns the messages preceding one archived message,
// newest first, or ErrNotFound when that message is not archived. Unlike
// ListMessages with a time, it keeps messages that share the cursor's second.
// A cursor that was revoked since it was listed still works: MarkDeleted
// keeps its timestamp and seq.
func (s *Store) ListMessagesBefore(ctx context.Context, chatJID, messageID string, limit int) ([]Message, error) {
	cursor, err := one[Message](s.db.WithContext(ctx).Where("chat_jid = ? AND message_id = ?", chatJID, messageID))
	if err != nil {
		return nil, err
	}
	var msgs []Message
	err = s.db.WithContext(ctx).
		Where("chat_jid = ? AND deleted = ? AND (timestamp < ? OR (timestamp = ? AND seq < ?))",
			chatJID, false, cursor.Timestamp, cursor.Timestamp, cursor.Seq).
		Order("timestamp DESC").Order("seq DESC").Limit(clampLimit(limit)).Find(&msgs).Error
	return msgs, err
}

// RecentQuery selects messages in a time window, for RecentMessages.
type RecentQuery struct {
	// Since is inclusive and required; Until is exclusive and optional.
	Since, Until time.Time
	// ChatJID restricts the result to one chat when set.
	ChatJID string
	// IncludeFromMe also returns the account's own messages.
	IncludeFromMe bool
	Limit         int
}

// RecentMessages returns messages in the window, newest first, leaving out
// status updates unless ChatJID asks for them. When more than the limit
// match, it returns the newest ones and reports truncated.
func (s *Store) RecentMessages(ctx context.Context, q RecentQuery) (msgs []Message, truncated bool, err error) {
	limit := clampLimit(q.Limit)
	tx := s.db.WithContext(ctx).Where("timestamp >= ? AND deleted = ?", q.Since.Unix(), false)
	if !q.Until.IsZero() {
		tx = tx.Where("timestamp < ?", q.Until.Unix())
	}
	if q.ChatJID != "" {
		tx = tx.Where("chat_jid = ?", q.ChatJID)
	} else {
		tx = tx.Where("chat_jid <> ?", StatusChat)
	}
	if !q.IncludeFromMe {
		tx = tx.Where("from_me = ?", false)
	}
	err = tx.Order("timestamp DESC").Order("seq DESC").Limit(limit + 1).Find(&msgs).Error
	if err != nil {
		return nil, false, err
	}
	if len(msgs) > limit {
		return msgs[:limit], true, nil
	}
	return msgs, false, nil
}

// ApplyEdit replaces an archived message's content with an edit made at
// editedAt (Unix seconds). It reports false when nothing changed: the message
// isn't archived, was deleted, or already reflects a later edit, so late or
// replayed edits never overwrite newer content.
//
// ref is the new media_ref of a text message, whose ref (if any) holds the
// pre-edit text and so is always replaced: pass nil unless the edit has to be
// rebuilt later. A message with media keeps its ref, which downloads need.
func (s *Store) ApplyEdit(ctx context.Context, chatJID, messageID, text string, mediaType MediaKind, ref []byte, editedAt int64) (bool, error) {
	res := s.db.WithContext(ctx).Model(&Message{}).
		Where("chat_jid = ? AND message_id = ? AND deleted = ? AND edited_at < ?", chatJID, messageID, false, editedAt).
		Updates(map[string]any{
			"text":       stripNUL(text),
			"media_type": mediaType,
			"media_ref":  gorm.Expr("CASE WHEN messages.media_type = '' THEN ? ELSE messages.media_ref END", ref),
			"edited_at":  editedAt,
		})
	return res.RowsAffected > 0, res.Error
}

// MarkDeleted records that a message was deleted for everyone and clears its
// text, removing it from the search index too, and drops its receipts and,
// for a poll, its votes. The row is kept so a later edit or replay cannot
// bring the message back. It reports false when the message isn't archived
// or was already deleted.
func (s *Store) MarkDeleted(ctx context.Context, chatJID, messageID string) (bool, error) {
	var deleted bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&Message{}).
			Where("chat_jid = ? AND message_id = ? AND deleted = ?", chatJID, messageID, false).
			Updates(map[string]any{"deleted": true, "text": "", "media_ref": nil})
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		deleted = true
		// Who read it and how people voted go with the message.
		if err := tx.Where("chat_jid = ? AND message_id = ?", chatJID, messageID).Delete(&Receipt{}).Error; err != nil {
			return err
		}
		return tx.Where("chat_jid = ? AND poll_id = ?", chatJID, messageID).Delete(&PollVote{}).Error
	})
	return deleted, err
}

// KeepMessage records that a message was kept in the chat for everyone, so
// its disappearing timer no longer applies. It reports false when the
// message isn't archived, was already deleted, or has no timer.
func (s *Store) KeepMessage(ctx context.Context, chatJID, messageID string) (bool, error) {
	res := s.db.WithContext(ctx).Model(&Message{}).
		Where("chat_jid = ? AND message_id = ? AND deleted = ? AND expires_at > 0", chatJID, messageID, false).
		Update("expires_at", 0)
	return res.RowsAffected > 0, res.Error
}

// ExpireMessages deletes, the way MarkDeleted does, every message whose
// disappearing timer ran out at or before now, and reports how many.
func (s *Store) ExpireMessages(ctx context.Context, now int64) (int64, error) {
	var expired int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		due := func() *gorm.DB {
			return tx.Model(&Message{}).Select("chat_jid, message_id").
				Where("expires_at > 0 AND expires_at <= ? AND deleted = ?", now, false)
		}
		// Receipts and votes first: once marked deleted, the messages no longer match.
		if err := tx.Where("(chat_jid, message_id) IN (?)", due()).Delete(&Receipt{}).Error; err != nil {
			return err
		}
		if err := tx.Where("(chat_jid, poll_id) IN (?)", due()).Delete(&PollVote{}).Error; err != nil {
			return err
		}
		res := tx.Model(&Message{}).
			Where("expires_at > 0 AND expires_at <= ? AND deleted = ?", now, false).
			Updates(map[string]any{"deleted": true, "text": "", "media_ref": nil})
		expired = res.RowsAffected
		return res.Error
	})
	return expired, err
}

// ErrNotFound is returned when a requested message is not in the archive.
var ErrNotFound = errors.New("not found")

// MessageContext returns a message with up to before messages preceding it
// and up to after messages following it in the same chat, oldest first, and
// the index of the message itself in that slice. Order matches ListMessages:
// by timestamp, then archive sequence for messages in the same second.
func (s *Store) MessageContext(ctx context.Context, chatJID, messageID string, before, after int) ([]Message, int, error) {
	target, err := s.MessageByID(ctx, chatJID, messageID)
	if err != nil {
		return nil, 0, err
	}
	db := s.db.WithContext(ctx)

	var prev, next []Message
	if before > 0 {
		err = db.Where("chat_jid = ? AND deleted = ? AND (timestamp < ? OR (timestamp = ? AND seq < ?))",
			chatJID, false, target.Timestamp, target.Timestamp, target.Seq).
			Order("timestamp DESC").Order("seq DESC").Limit(before).Find(&prev).Error
		if err != nil {
			return nil, 0, err
		}
		slices.Reverse(prev)
	}
	if after > 0 {
		err = db.Where("chat_jid = ? AND deleted = ? AND (timestamp > ? OR (timestamp = ? AND seq > ?))",
			chatJID, false, target.Timestamp, target.Timestamp, target.Seq).
			Order("timestamp ASC").Order("seq ASC").Limit(after).Find(&next).Error
		if err != nil {
			return nil, 0, err
		}
	}

	out := make([]Message, 0, len(prev)+1+len(next))
	out = append(out, prev...)
	out = append(out, target)
	out = append(out, next...)
	return out, len(prev), nil
}

// MessageByID returns one archived message. Deleted messages count as not
// found, since nothing should be done with them.
func (s *Store) MessageByID(ctx context.Context, chatJID, messageID string) (Message, error) {
	return one[Message](s.db.WithContext(ctx).
		Where("chat_jid = ? AND message_id = ? AND deleted = ?", chatJID, messageID, false))
}

// one returns the first row tx selects, or ErrNotFound when it selects none.
func one[T any](tx *gorm.DB) (T, error) {
	var v, zero T
	res := tx.Limit(1).Find(&v)
	if res.Error != nil {
		return zero, res.Error
	}
	if res.RowsAffected == 0 {
		return zero, ErrNotFound
	}
	return v, nil
}

// LatestIncoming returns up to limit of the newest messages others sent in a
// chat, newest first.
func (s *Store) LatestIncoming(ctx context.Context, chatJID string, limit int) ([]Message, error) {
	var msgs []Message
	err := s.db.WithContext(ctx).
		Where("chat_jid = ? AND from_me = ? AND deleted = ?", chatJID, false, false).
		Order("timestamp DESC").Order("seq DESC").Limit(clampLimit(limit)).Find(&msgs).Error
	return msgs, err
}

// OldestMessage returns the earliest archived message in a chat, the anchor
// for asking the phone for older history. It returns ErrNotFound for a chat
// without messages.
func (s *Store) OldestMessage(ctx context.Context, chatJID string) (Message, error) {
	return one[Message](s.db.WithContext(ctx).Where("chat_jid = ?", chatJID).
		Order("timestamp ASC").Order("seq ASC"))
}

// CountBefore counts a chat's messages sent strictly before ts (Unix seconds).
func (s *Store) CountBefore(ctx context.Context, chatJID string, ts int64) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Model(&Message{}).
		Where("chat_jid = ? AND timestamp < ?", chatJID, ts).Count(&n).Error
	return n, err
}

// ChatsByJID returns the stored chats among jids, keyed by JID.
func (s *Store) ChatsByJID(ctx context.Context, jids []string) (map[string]Chat, error) {
	out := make(map[string]Chat, len(jids))
	if len(jids) == 0 {
		return out, nil
	}
	var chats []Chat
	if err := s.db.WithContext(ctx).Where("jid IN ?", jids).Find(&chats).Error; err != nil {
		return nil, err
	}
	for _, c := range chats {
		out[c.JID] = c
	}
	return out, nil
}

// SearchMessages full-text searches message text, optionally within one chat,
// best matches first. Status updates are only searched when chatJID is the
// status chat.
func (s *Store) SearchMessages(ctx context.Context, query, chatJID string, limit int) ([]Message, error) {
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("search query is empty")
	}
	tx := s.search.apply(s.db.WithContext(ctx).Model(&Message{}), query).Where("messages.deleted = ?", false)
	if chatJID != "" {
		tx = tx.Where("messages.chat_jid = ?", chatJID)
	} else {
		tx = tx.Where("messages.chat_jid <> ?", StatusChat)
	}
	var msgs []Message
	err := tx.Order("messages.timestamp DESC").Limit(clampLimit(limit)).Find(&msgs).Error
	return msgs, err
}

func clampLimit(limit int) int {
	if limit <= 0 {
		return DefaultLimit
	}
	return min(limit, MaxLimit)
}
