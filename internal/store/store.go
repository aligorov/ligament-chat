package store

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/aligorov/ligament-chat/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrForbidden       = errors.New("forbidden")
	ErrMessageNotFound = errors.New("message not found")
	ErrCannotEdit      = errors.New("cannot edit message")
)

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

type Store struct {
	pool *pgxpool.Pool
}

func NewStore() *Store {
	return &Store{}
}

func (s *Store) Close() {
	if s.pool != nil {
		s.pool.Close()
	}
}

func (s *Store) AttachPostgres(ctx context.Context, connStr string) error {
	cfg, err := pgxpool.ParseConfig(connStr)
	if err != nil {
		return fmt.Errorf("store: parse pgx config: %w", err)
	}
	cfg.MaxConns = 25
	cfg.MinConns = 2
	cfg.MaxConnIdleTime = 5 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("store: connect to postgres: %w", err)
	}
	s.pool = pool

	return s.migrate(ctx)
}

func (s *Store) migrate(ctx context.Context) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Консультативная блокировка миграций chat: 7710097
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7710097)`); err != nil {
		return fmt.Errorf("store: advisory lock failed: %w", err)
	}

	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS chat_schema_migrations (
		name TEXT PRIMARY KEY,
		checksum TEXT NOT NULL,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		return fmt.Errorf("store: create migrations table: %w", err)
	}

	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)

	for _, name := range names {
		body, err := migrations.FS.ReadFile(name)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		checksum := hex.EncodeToString(sum[:])

		var prevChecksum string
		err = tx.QueryRow(ctx, `SELECT checksum FROM chat_schema_migrations WHERE name = $1`, name).Scan(&prevChecksum)
		if err == nil {
			if prevChecksum != checksum {
				return fmt.Errorf("store: migration %s checksum mismatch", name)
			}
			continue
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		if _, err := tx.Exec(ctx, string(body)); err != nil {
			return fmt.Errorf("store: run migration %s: %w", name, err)
		}

		if _, err := tx.Exec(ctx, `INSERT INTO chat_schema_migrations (name, checksum) VALUES ($1, $2)`, name, checksum); err != nil {
			return fmt.Errorf("store: record migration %s: %w", name, err)
		}
	}

	return tx.Commit(ctx)
}

// SaveTrust регистрирует или обновляет публичный ключ Core и секрет обратных вебхуков.
func (s *Store) SaveTrust(ctx context.Context, instanceID, pubKeyHex, tenantScope string, webhookSecrets ...string) error {
	webhookSecret := ""
	if len(webhookSecrets) > 0 {
		webhookSecret = webhookSecrets[0]
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO auth_trust (instance_id, public_key_hex, tenant_scope, webhook_secret, updated_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (instance_id) DO UPDATE
		SET public_key_hex = EXCLUDED.public_key_hex,
		    tenant_scope = EXCLUDED.tenant_scope,
		    webhook_secret = CASE WHEN EXCLUDED.webhook_secret <> '' THEN EXCLUDED.webhook_secret ELSE auth_trust.webhook_secret END,
		    updated_at = NOW()
	`, instanceID, pubKeyHex, tenantScope, webhookSecret)
	return err
}

// CountTrusts возвращает число зарегистрированных доверенных инстансов Core.
func (s *Store) CountTrusts(ctx context.Context) (int, error) {
	var count int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM auth_trust`).Scan(&count)
	return count, err
}

// GetPrimaryWebhookSecret возвращает секрет обратных вебхуков доверенного инстанса Core.
func (s *Store) GetPrimaryWebhookSecret(ctx context.Context) string {
	if s == nil || s.pool == nil {
		return ""
	}
	var secret string
	_ = s.pool.QueryRow(ctx, `SELECT webhook_secret FROM auth_trust WHERE webhook_secret <> '' ORDER BY updated_at DESC LIMIT 1`).Scan(&secret)
	return secret
}

// GetTrust возвращает Ed25519 публичный ключ для указанного instance_id.
func (s *Store) GetTrust(ctx context.Context, instanceID string) (ed25519.PublicKey, string, error) {
	var pubHex, tenant string
	err := s.pool.QueryRow(ctx, `SELECT public_key_hex, tenant_scope FROM auth_trust WHERE instance_id = $1`, instanceID).Scan(&pubHex, &tenant)
	if err != nil {
		return nil, "", err
	}
	pubBytes, err := hex.DecodeString(pubHex)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return nil, "", errors.New("store: invalid public key bytes in db")
	}
	return ed25519.PublicKey(pubBytes), tenant, nil
}

// CreateChat создаёт новый чат с топиком по умолчанию (если форум).
func (s *Store) CreateChat(ctx context.Context, chat *Chat, initialMembers []string, rules []GroupAccessRule) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if chat.ID == uuid.Nil {
		chat.ID = uuid.New()
	}

	err = tx.QueryRow(ctx, `
		INSERT INTO chats (id, kind, title, description, avatar_url, is_forum, is_archived, created_by, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW(), NOW())
		RETURNING created_at, updated_at
	`, chat.ID, chat.Kind, chat.Title, chat.Description, chat.AvatarURL, chat.IsForum, chat.IsArchived, chat.CreatedBy).
		Scan(&chat.CreatedAt, &chat.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create chat: %w", err)
	}

	// Если чат в режиме форума, создаём основной топик "Общий"
	if chat.IsForum {
		_, err = tx.Exec(ctx, `
			INSERT INTO chat_topics (chat_id, title, icon_emoji, is_general, created_by, created_at, updated_at)
			VALUES ($1, 'Общий', '💬', TRUE, $2, NOW(), NOW())
			ON CONFLICT (chat_id, title) DO NOTHING
		`, chat.ID, chat.CreatedBy)
		if err != nil {
			return fmt.Errorf("create general topic: %w", err)
		}
	}

	// Добавляем создателя как admin
	_, err = tx.Exec(ctx, `
		INSERT INTO chat_members (chat_id, user_id, role, joined_at)
		VALUES ($1, $2, 'admin', NOW())
		ON CONFLICT (chat_id, user_id) DO NOTHING
	`, chat.ID, chat.CreatedBy)
	if err != nil {
		return fmt.Errorf("add creator member: %w", err)
	}

	// Добавляем остальных участников
	for _, m := range initialMembers {
		if m == chat.CreatedBy || m == "" {
			continue
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO chat_members (chat_id, user_id, role, joined_at)
			VALUES ($1, $2, 'member', NOW())
			ON CONFLICT (chat_id, user_id) DO NOTHING
		`, chat.ID, m)
		if err != nil {
			return fmt.Errorf("add member %s: %w", m, err)
		}
	}

	// Добавляем правила доступа
	for _, r := range rules {
		_, err = tx.Exec(ctx, `
			INSERT INTO group_access_rules (id, chat_id, rule_type, target_name, can_write, can_call, is_moderator, created_at)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, NOW())
		`, chat.ID, r.RuleType, r.TargetName, r.CanWrite, r.CanCall, r.IsModerator)
		if err != nil {
			return fmt.Errorf("add access rule: %w", err)
		}
	}

	return tx.Commit(ctx)
}

// GetChat возвращает информацию о чате по ID (с адаптивным заголовком для direct-диалогов).
func (s *Store) GetChat(ctx context.Context, chatID uuid.UUID, forUserID string) (*Chat, error) {
	var c Chat
	err := s.pool.QueryRow(ctx, `
		SELECT c.id, c.kind,
		       CASE
		           WHEN c.kind = 'direct' THEN COALESCE(
		               NULLIF((SELECT cm_peer.display_name FROM chat_members cm_peer WHERE cm_peer.chat_id = c.id AND cm_peer.user_id != $2 LIMIT 1), ''),
		               NULLIF((SELECT cm_peer.user_id FROM chat_members cm_peer WHERE cm_peer.chat_id = c.id AND cm_peer.user_id != $2 LIMIT 1), ''),
		               c.title
		           )
		           ELSE c.title
		       END AS title,
		       c.description, c.avatar_url, c.is_forum, c.is_archived, c.created_by, c.created_at, c.updated_at,
		       COALESCE((SELECT cm_peer.user_id FROM chat_members cm_peer WHERE cm_peer.chat_id = c.id AND cm_peer.user_id != $2 LIMIT 1), '') AS peer_user_id,
		       COALESCE((SELECT cm.role FROM chat_members cm WHERE cm.chat_id = c.id AND cm.user_id = $2 LIMIT 1), 'member') AS my_role
		FROM chats c WHERE c.id = $1
	`, chatID, forUserID).Scan(&c.ID, &c.Kind, &c.Title, &c.Description, &c.AvatarURL, &c.IsForum, &c.IsArchived, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt, &c.PeerUserID, &c.MyRole)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// GetOrCreateDirectChat находит существующий или создаёт новый прямой диалог 1-на-1 между user1 и user2.
func (s *Store) GetOrCreateDirectChat(ctx context.Context, user1, user2, user1Name, user2Name string) (*Chat, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("store: nil pool")
	}

	user1 = strings.TrimSpace(user1)
	user2 = strings.TrimSpace(user2)
	if user1 == "" || user2 == "" {
		return nil, fmt.Errorf("store: empty users for direct chat")
	}
	user1Name = strings.TrimSpace(user1Name)
	if user1Name == "" {
		user1Name = user1
	}
	user2Name = strings.TrimSpace(user2Name)
	if user2Name == "" {
		user2Name = user2
	}

	// 1. Поиск существующего direct-диалога между этими двумя участниками
	var existID uuid.UUID
	err := s.pool.QueryRow(ctx, `
		SELECT cm1.chat_id
		FROM chat_members cm1
		JOIN chat_members cm2 ON cm1.chat_id = cm2.chat_id
		JOIN chats c ON c.id = cm1.chat_id
		WHERE c.kind = 'direct' AND cm1.user_id = $1 AND cm2.user_id = $2
		LIMIT 1
	`, user1, user2).Scan(&existID)

	if err == nil && existID != uuid.Nil {
		// Освежаем display_name участников при наличии актуальных имен
		if user1Name != "" && user1Name != user1 {
			_, _ = s.pool.Exec(ctx, `
				UPDATE chat_members SET display_name = $3 WHERE chat_id = $1 AND user_id = $2
			`, existID, user1, user1Name)
		}
		if user2Name != "" && user2Name != user2 {
			_, _ = s.pool.Exec(ctx, `
				UPDATE chat_members SET display_name = $3 WHERE chat_id = $1 AND user_id = $2
			`, existID, user2, user2Name)
		}
		return s.GetChat(ctx, existID, user1)
	}

	// 2. Создание нового диалога
	chatID := uuid.New()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin direct chat tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	chat := &Chat{
		ID:        chatID,
		Kind:      ChatKindDirect,
		Title:     user2Name,
		CreatedBy: user1,
	}

	err = tx.QueryRow(ctx, `
		INSERT INTO chats (id, kind, title, description, avatar_url, is_forum, is_archived, created_by, created_at, updated_at)
		VALUES ($1, 'direct', $2, '', '', FALSE, FALSE, $3, NOW(), NOW())
		RETURNING created_at, updated_at
	`, chatID, user2Name, user1).Scan(&chat.CreatedAt, &chat.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("insert direct chat: %w", err)
	}

	// Добавляем обоих участников с их читаемыми именами (display_name)
	_, err = tx.Exec(ctx, `
		INSERT INTO chat_members (chat_id, user_id, display_name, role, joined_at)
		VALUES ($1, $2, $3, 'member', NOW())
		ON CONFLICT (chat_id, user_id) DO UPDATE SET display_name = EXCLUDED.display_name
	`, chatID, user1, user1Name)
	if err != nil {
		return nil, fmt.Errorf("add direct member 1: %w", err)
	}

	if user1 != user2 {
		_, err = tx.Exec(ctx, `
			INSERT INTO chat_members (chat_id, user_id, display_name, role, joined_at)
			VALUES ($1, $2, $3, 'member', NOW())
			ON CONFLICT (chat_id, user_id) DO UPDATE SET display_name = EXCLUDED.display_name
		`, chatID, user2, user2Name)
		if err != nil {
			return nil, fmt.Errorf("add direct member 2: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit direct chat: %w", err)
	}

	return s.GetChat(ctx, chatID, user1)
}

// DeleteChat удаляет чат и все связанные каскадные сущности (сообщения, топики, вложения).
func (s *Store) DeleteChat(ctx context.Context, chatID uuid.UUID, userID string, isAdmin bool) error {
	var kind, createdBy string
	err := s.pool.QueryRow(ctx, `SELECT kind, created_by FROM chats WHERE id = $1`, chatID).Scan(&kind, &createdBy)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}

	if !isAdmin {
		if kind == "direct" {
			var isMember bool
			_ = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM chat_members WHERE chat_id = $1 AND user_id = $2)`, chatID, userID).Scan(&isMember)
			if !isMember {
				return fmt.Errorf("forbidden: not a participant of this direct chat")
			}
		} else if createdBy != userID {
			return fmt.Errorf("forbidden: only creator or admin can delete chat")
		}
	}

	_, err = s.pool.Exec(ctx, `DELETE FROM chats WHERE id = $1`, chatID)
	return err
}

// ListUserChats возвращает список чатов пользователя с вычисленным количеством непрочитанных сообщений.
func (s *Store) ListUserChats(ctx context.Context, userID string, groups []string, dept, role string) ([]Chat, error) {
	// Суперпользователь или chat_admin видит все чаты, иначе только те, где участник или есть правило доступа
	isAdmin := role == "chat_admin" || role == "admin" || role == "superadmin"

	query := `
		SELECT c.id, c.kind,
		       CASE
		           WHEN c.kind = 'direct' THEN COALESCE(
		               NULLIF((SELECT cm_peer.display_name FROM chat_members cm_peer WHERE cm_peer.chat_id = c.id AND cm_peer.user_id != $1 LIMIT 1), ''),
		               NULLIF((SELECT cm_peer.user_id FROM chat_members cm_peer WHERE cm_peer.chat_id = c.id AND cm_peer.user_id != $1 LIMIT 1), ''),
		               c.title
		           )
		           ELSE c.title
		       END AS title,
		       c.description, c.avatar_url, c.is_forum, c.is_archived, c.created_by, c.created_at, c.updated_at,
		       COALESCE((
		           SELECT COUNT(*)
		           FROM messages m
		           LEFT JOIN topic_participants tp ON tp.chat_id = m.chat_id AND tp.topic_id = m.topic_id AND tp.user_id = $1
		           WHERE m.chat_id = c.id AND m.id > COALESCE(tp.last_read_message_id, 0)
		       ), 0) AS unread_count,
		       COALESCE((SELECT cm_peer.user_id FROM chat_members cm_peer WHERE cm_peer.chat_id = c.id AND cm_peer.user_id != $1 LIMIT 1), '') AS peer_user_id,
		       CASE
		           WHEN $2 = TRUE THEN 'admin'
		           WHEN $5 = 'moderator' OR $5 = 'operator' THEN 'moderator'
		           ELSE COALESCE(
		               (SELECT cm.role FROM chat_members cm WHERE cm.chat_id = c.id AND cm.user_id = $1 LIMIT 1),
		               (SELECT CASE WHEN bool_or(gar.is_moderator) THEN 'moderator' WHEN bool_or(gar.can_write) THEN 'member' ELSE 'viewer' END
		                FROM group_access_rules gar
		                WHERE gar.chat_id = c.id AND (
		                    (gar.rule_type = 'ad_group' AND gar.target_name = ANY($3))
		                    OR (gar.rule_type = 'department' AND gar.target_name = $4)
		                    OR (gar.rule_type = 'user' AND gar.target_name = $1)
		                )),
		               'member'
		           )
		       END AS my_role
		FROM chats c
		WHERE c.is_archived = FALSE AND (
		    $2 = TRUE
		    OR EXISTS (SELECT 1 FROM chat_members cm WHERE cm.chat_id = c.id AND cm.user_id = $1)
		    OR EXISTS (
		        SELECT 1 FROM group_access_rules gar
		        WHERE gar.chat_id = c.id AND (
		            (gar.rule_type = 'ad_group' AND gar.target_name = ANY($3))
		            OR (gar.rule_type = 'department' AND gar.target_name = $4)
		            OR (gar.rule_type = 'user' AND gar.target_name = $1)
		        )
		    )
		)
		ORDER BY c.updated_at DESC
	`

	rows, err := s.pool.Query(ctx, query, userID, isAdmin, groups, dept, role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var chats []Chat
	for rows.Next() {
		var c Chat
		if err := rows.Scan(&c.ID, &c.Kind, &c.Title, &c.Description, &c.AvatarURL, &c.IsForum, &c.IsArchived, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt, &c.UnreadCount, &c.PeerUserID, &c.MyRole); err != nil {
			return nil, err
		}
		chats = append(chats, c)
	}
	return chats, rows.Err()
}

// CreateTopic создаёт новый топик в форуме.
func (s *Store) CreateTopic(ctx context.Context, topic *ChatTopic) error {
	err := s.pool.QueryRow(ctx, `
		INSERT INTO chat_topics (chat_id, title, icon_emoji, is_general, is_closed, is_pinned, created_by, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW(), NOW())
		RETURNING id, created_at, updated_at
	`, topic.ChatID, topic.Title, topic.IconEmoji, topic.IsGeneral, topic.IsClosed, topic.IsPinned, topic.CreatedBy).
		Scan(&topic.ID, &topic.CreatedAt, &topic.UpdatedAt)
	return err
}

// ListChatTopics возвращает топики форума с количеством непрочитанных сообщений для пользователя.
func (s *Store) ListChatTopics(ctx context.Context, chatID uuid.UUID, userID string) ([]ChatTopic, error) {
	query := `
		SELECT ct.id, ct.chat_id, ct.title, ct.icon_emoji, ct.is_general, ct.is_closed, ct.is_pinned, ct.created_by, ct.created_at, ct.updated_at,
		       COALESCE((
		           SELECT COUNT(*)
		           FROM messages m
		           LEFT JOIN topic_participants tp ON tp.chat_id = m.chat_id AND tp.topic_id = m.topic_id AND tp.user_id = $2
		           WHERE m.chat_id = ct.chat_id AND m.topic_id = ct.id AND m.id > COALESCE(tp.last_read_message_id, 0)
		       ), 0) AS unread_count
		FROM chat_topics ct
		WHERE ct.chat_id = $1
		ORDER BY ct.is_pinned DESC, ct.is_general DESC, ct.updated_at DESC
	`
	rows, err := s.pool.Query(ctx, query, chatID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var topics []ChatTopic
	for rows.Next() {
		var t ChatTopic
		if err := rows.Scan(&t.ID, &t.ChatID, &t.Title, &t.IconEmoji, &t.IsGeneral, &t.IsClosed, &t.IsPinned, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt, &t.UnreadCount); err != nil {
			return nil, err
		}
		topics = append(topics, t)
	}
	return topics, rows.Err()
}

// GetTopic возвращает топик по ID в рамках чата.
func (s *Store) GetTopic(ctx context.Context, chatID uuid.UUID, topicID int64) (*ChatTopic, error) {
	var t ChatTopic
	err := s.pool.QueryRow(ctx, `
		SELECT id, chat_id, title, icon_emoji, is_general, is_closed, is_pinned, created_by, created_at, updated_at
		FROM chat_topics
		WHERE chat_id = $1 AND id = $2
	`, chatID, topicID).Scan(&t.ID, &t.ChatID, &t.Title, &t.IconEmoji, &t.IsGeneral, &t.IsClosed, &t.IsPinned, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// UpdateTopic обновляет заголовок, иконку, статус закрытия и закрепления топика.
func (s *Store) UpdateTopic(ctx context.Context, chatID uuid.UUID, topicID int64, title, iconEmoji string, isPinned, isClosed *bool) (*ChatTopic, error) {
	current, err := s.GetTopic(ctx, chatID, topicID)
	if err != nil {
		return nil, err
	}
	newTitle := current.Title
	if trimmed := strings.TrimSpace(title); trimmed != "" {
		newTitle = trimmed
	}
	newIcon := current.IconEmoji
	if trimmed := strings.TrimSpace(iconEmoji); trimmed != "" {
		newIcon = trimmed
	}
	newPinned := current.IsPinned
	if isPinned != nil {
		newPinned = *isPinned
	}
	newClosed := current.IsClosed
	if isClosed != nil {
		newClosed = *isClosed
	}

	var updated ChatTopic
	err = s.pool.QueryRow(ctx, `
		UPDATE chat_topics
		SET title = $1, icon_emoji = $2, is_pinned = $3, is_closed = $4, updated_at = NOW()
		WHERE chat_id = $5 AND id = $6
		RETURNING id, chat_id, title, icon_emoji, is_general, is_closed, is_pinned, created_by, created_at, updated_at
	`, newTitle, newIcon, newPinned, newClosed, chatID, topicID).Scan(
		&updated.ID, &updated.ChatID, &updated.Title, &updated.IconEmoji, &updated.IsGeneral, &updated.IsClosed, &updated.IsPinned, &updated.CreatedBy, &updated.CreatedAt, &updated.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// DeleteTopic удаляет топик и все связанные с ним сообщения и отметки прочтения.
// Возвращает пути файлов вложений удалённого топика для очистки диска.
func (s *Store) DeleteTopic(ctx context.Context, chatID uuid.UUID, topicID int64) ([]string, error) {
	topic, err := s.GetTopic(ctx, chatID, topicID)
	if err != nil {
		return nil, err
	}
	if topic.IsGeneral {
		return nil, errors.New("cannot_delete_general_topic")
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	paths, err := deleteAttachmentsTx(ctx, tx, `
		DELETE FROM attachments
		WHERE chat_id = $1 AND message_id IN (SELECT id FROM messages WHERE chat_id = $1 AND topic_id = $2)
		RETURNING storage_path`, chatID, topicID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM messages WHERE chat_id = $1 AND topic_id = $2`, chatID, topicID); err != nil {
		return nil, fmt.Errorf("delete topic messages: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM topic_participants WHERE chat_id = $1 AND topic_id = $2`, chatID, topicID); err != nil {
		return nil, fmt.Errorf("delete topic participants: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM chat_topics WHERE chat_id = $1 AND id = $2`, chatID, topicID); err != nil {
		return nil, fmt.Errorf("delete chat topic: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return paths, nil
}

func deleteAttachmentsTx(ctx context.Context, tx pgx.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("delete attachments: %w", err)
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, rows.Err()
}

// SendMessage сохраняет сообщение в чат с монотонным ID и поддержкой идемпотентности.
// SendMessage сохраняет сообщение в чат с монотонным ID, поддержкой идемпотентности и привязкой вложений.
func (s *Store) SendMessage(ctx context.Context, msg *Message, attachmentIDs []uuid.UUID) error {
	metaJSON, err := json.Marshal(msg.Metadata)
	if err != nil {
		metaJSON = []byte("{}")
	}

	err = s.pool.QueryRow(ctx, `
		INSERT INTO messages (chat_id, topic_id, sender_id, sender_name, client_msg_id, reply_to_id, body, kind, secret_ttl_seconds, secret_read_at, metadata, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NOW())
		ON CONFLICT (chat_id, client_msg_id) WHERE client_msg_id <> ''
		DO UPDATE SET edited_at = messages.edited_at
		RETURNING id, created_at
	`, msg.ChatID, msg.TopicID, msg.SenderID, msg.SenderName, msg.ClientMsgID, msg.ReplyToID, msg.Body, msg.Kind, msg.SecretTTLSeconds, msg.SecretReadAt, metaJSON).
		Scan(&msg.ID, &msg.CreatedAt)
	if err != nil {
		return fmt.Errorf("store: insert message: %w", err)
	}

	// Привязываем вложения к созданному сообщению
	if len(attachmentIDs) > 0 {
		_, _ = s.pool.Exec(ctx, `
			UPDATE attachments
			SET message_id = $1
			WHERE id = ANY($2) AND chat_id = $3
		`, msg.ID, attachmentIDs, msg.ChatID)

		attRows, aErr := s.pool.Query(ctx, `
			SELECT id, message_id, chat_id, file_name, file_size, content_type, storage_path, sha256_hex, created_at
			FROM attachments WHERE message_id = $1
		`, msg.ID)
		if aErr == nil {
			defer attRows.Close()
			for attRows.Next() {
				var a Attachment
				if scanErr := attRows.Scan(&a.ID, &a.MessageID, &a.ChatID, &a.FileName, &a.FileSize, &a.ContentType, &a.StoragePath, &a.SHA256Hex, &a.CreatedAt); scanErr == nil {
					msg.Attachments = append(msg.Attachments, a)
				}
			}
		}
	}

	// При наличии читаемого имени отправителя обновляем display_name в участниках чата
	if msg.SenderName != "" && msg.SenderName != msg.SenderID {
		_, _ = s.pool.Exec(ctx, `
			UPDATE chat_members
			SET display_name = $3
			WHERE chat_id = $1 AND user_id = $2 AND (display_name = '' OR display_name = user_id)
		`, msg.ChatID, msg.SenderID, msg.SenderName)
	}

	// Подтягиваем превью цитируемого сообщения
	if msg.ReplyToID != nil && *msg.ReplyToID > 0 {
		var r ReplyPreview
		if rErr := s.pool.QueryRow(ctx, `
			SELECT id, sender_id, sender_name, body
			FROM messages
			WHERE id = $1 AND chat_id = $2 AND deleted_at IS NULL
		`, *msg.ReplyToID, msg.ChatID).Scan(&r.ID, &r.SenderID, &r.SenderName, &r.Body); rErr == nil {
			msg.ReplyTo = &r
		}
	}

	// Обновляем updated_at у чата и топика
	_, _ = s.pool.Exec(ctx, `UPDATE chats SET updated_at = NOW() WHERE id = $1`, msg.ChatID)
	if msg.TopicID > 0 {
		_, _ = s.pool.Exec(ctx, `UPDATE chat_topics SET updated_at = NOW() WHERE id = $1`, msg.TopicID)
	}

	return nil
}

// ListMessages возвращает сообщения чата/топика до указанного beforeID (пагинация назад) или последние, включая вложения.
// Сообщения, удалённые для всех или скрытые пользователем (message_deletions), исключаются.
func (s *Store) ListMessages(ctx context.Context, chatID uuid.UUID, topicID int64, beforeID int64, limit int, forUserID string) ([]Message, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	var rows pgx.Rows
	var err error

	if beforeID > 0 {
		rows, err = s.pool.Query(ctx, `
			SELECT m.id, m.chat_id, m.topic_id, m.sender_id, m.sender_name, m.client_msg_id, m.reply_to_id, m.body, m.kind, m.secret_ttl_seconds, m.secret_read_at, m.metadata, m.created_at, m.edited_at, m.deleted_at,
			       r.id, r.sender_id, r.sender_name, r.body
			FROM messages m
			LEFT JOIN messages r ON m.reply_to_id = r.id AND r.deleted_at IS NULL
			WHERE m.chat_id = $1 AND m.topic_id = $2 AND m.id < $3
			  AND m.deleted_at IS NULL
			  AND NOT EXISTS (
			      SELECT 1 FROM message_deletions md WHERE md.message_id = m.id AND md.user_id = $4
			  )
			ORDER BY m.id DESC
			LIMIT $5
		`, chatID, topicID, beforeID, forUserID, limit)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT m.id, m.chat_id, m.topic_id, m.sender_id, m.sender_name, m.client_msg_id, m.reply_to_id, m.body, m.kind, m.secret_ttl_seconds, m.secret_read_at, m.metadata, m.created_at, m.edited_at, m.deleted_at,
			       r.id, r.sender_id, r.sender_name, r.body
			FROM messages m
			LEFT JOIN messages r ON m.reply_to_id = r.id AND r.deleted_at IS NULL
			WHERE m.chat_id = $1 AND m.topic_id = $2
			  AND m.deleted_at IS NULL
			  AND NOT EXISTS (
			      SELECT 1 FROM message_deletions md WHERE md.message_id = m.id AND md.user_id = $3
			  )
			ORDER BY m.id DESC
			LIMIT $4
		`, chatID, topicID, forUserID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []Message
	var msgIDs []int64
	for rows.Next() {
		var m Message
		var metaRaw []byte
		var rID *int64
		var rSenderID, rSenderName, rBody *string
		if err := rows.Scan(
			&m.ID, &m.ChatID, &m.TopicID, &m.SenderID, &m.SenderName, &m.ClientMsgID, &m.ReplyToID,
			&m.Body, &m.Kind, &m.SecretTTLSeconds, &m.SecretReadAt, &metaRaw, &m.CreatedAt, &m.EditedAt, &m.DeletedAt,
			&rID, &rSenderID, &rSenderName, &rBody,
		); err != nil {
			return nil, err
		}
		if len(metaRaw) > 0 {
			_ = json.Unmarshal(metaRaw, &m.Metadata)
		}
		if rID != nil {
			m.ReplyTo = &ReplyPreview{
				ID:         *rID,
				SenderID:   derefString(rSenderID),
				SenderName: derefString(rSenderName),
				Body:       derefString(rBody),
			}
		}
		msgs = append(msgs, m)
		msgIDs = append(msgIDs, m.ID)
	}

	// Загружаем вложения для всех выбранных сообщений
	if len(msgIDs) > 0 {
		attRows, aErr := s.pool.Query(ctx, `
			SELECT id, message_id, chat_id, file_name, file_size, content_type, storage_path, sha256_hex, created_at
			FROM attachments
			WHERE chat_id = $1 AND message_id = ANY($2)
		`, chatID, msgIDs)
		if aErr == nil {
			defer attRows.Close()
			attsByMsg := make(map[int64][]Attachment)
			for attRows.Next() {
				var a Attachment
				if scanErr := attRows.Scan(&a.ID, &a.MessageID, &a.ChatID, &a.FileName, &a.FileSize, &a.ContentType, &a.StoragePath, &a.SHA256Hex, &a.CreatedAt); scanErr == nil {
					if a.MessageID != nil {
						attsByMsg[*a.MessageID] = append(attsByMsg[*a.MessageID], a)
					}
				}
			}
			for i := range msgs {
				if atts, ok := attsByMsg[msgs[i].ID]; ok {
					msgs[i].Attachments = atts
				}
			}
		}
	}

	// Разворачиваем в хронологический порядок (id ASC)
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}

	return msgs, rows.Err()
}

// GetMessage возвращает сообщение по ID со вложениями
func (s *Store) GetMessage(ctx context.Context, messageID int64) (*Message, error) {
	var m Message
	var metaRaw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT id, chat_id, topic_id, sender_id, sender_name, client_msg_id, reply_to_id, body, kind, secret_ttl_seconds, secret_read_at, metadata, created_at, edited_at, deleted_at
		FROM messages
		WHERE id = $1
	`, messageID).Scan(
		&m.ID, &m.ChatID, &m.TopicID, &m.SenderID, &m.SenderName, &m.ClientMsgID, &m.ReplyToID,
		&m.Body, &m.Kind, &m.SecretTTLSeconds, &m.SecretReadAt, &metaRaw, &m.CreatedAt, &m.EditedAt, &m.DeletedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrMessageNotFound
		}
		return nil, err
	}
	if len(metaRaw) > 0 {
		_ = json.Unmarshal(metaRaw, &m.Metadata)
	}

	attRows, aErr := s.pool.Query(ctx, `
		SELECT id, message_id, chat_id, file_name, file_size, content_type, storage_path, sha256_hex, created_at
		FROM attachments WHERE message_id = $1
	`, m.ID)
	if aErr == nil {
		defer attRows.Close()
		for attRows.Next() {
			var a Attachment
			if scanErr := attRows.Scan(&a.ID, &a.MessageID, &a.ChatID, &a.FileName, &a.FileSize, &a.ContentType, &a.StoragePath, &a.SHA256Hex, &a.CreatedAt); scanErr == nil {
				m.Attachments = append(m.Attachments, a)
			}
		}
	}
	return &m, nil
}

// DeleteMessage удаляет сообщение: для всех (soft delete) или только у себя (message_deletions)
// При удалении «для всех» вложения удаляются из БД, их пути на диске возвращаются вызывающему.
func (s *Store) DeleteMessage(ctx context.Context, chatID uuid.UUID, messageID int64, userID string, forEveryone bool, isAdminOrMod bool) (*Message, []string, error) {
	var msg Message
	err := s.pool.QueryRow(ctx, `
		SELECT id, chat_id, topic_id, sender_id, sender_name, body, deleted_at
		FROM messages
		WHERE id = $1 AND chat_id = $2
	`, messageID, chatID).Scan(&msg.ID, &msg.ChatID, &msg.TopicID, &msg.SenderID, &msg.SenderName, &msg.Body, &msg.DeletedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrMessageNotFound
		}
		return nil, nil, fmt.Errorf("store: get message for delete: %w", err)
	}

	if forEveryone {
		if msg.SenderID != userID && !isAdminOrMod {
			return nil, nil, ErrForbidden
		}
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return nil, nil, err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `
			UPDATE messages
			SET deleted_at = NOW()
			WHERE id = $1 AND chat_id = $2
		`, messageID, chatID); err != nil {
			return nil, nil, fmt.Errorf("store: soft delete message: %w", err)
		}
		paths, err := deleteAttachmentsTx(ctx, tx, `DELETE FROM attachments WHERE message_id = $1 AND chat_id = $2 RETURNING storage_path`, messageID, chatID)
		if err != nil {
			return nil, nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, nil, err
		}
		return &msg, paths, nil
	} else {
		_, err = s.pool.Exec(ctx, `
			INSERT INTO message_deletions (user_id, message_id, chat_id, deleted_at)
			VALUES ($1, $2, $3, NOW())
			ON CONFLICT (user_id, message_id) DO NOTHING
		`, userID, messageID, chatID)
		if err != nil {
			return nil, nil, fmt.Errorf("store: insert message deletion: %w", err)
		}
	}

	return &msg, nil, nil
}

// EditMessage редактирует текст сообщения (только автор)
func (s *Store) EditMessage(ctx context.Context, chatID uuid.UUID, messageID int64, userID string, newBody string) (*Message, error) {
	var msg Message
	var metaRaw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT id, chat_id, topic_id, sender_id, sender_name, client_msg_id, reply_to_id, body, kind, metadata, created_at, edited_at, deleted_at
		FROM messages
		WHERE id = $1 AND chat_id = $2
	`, messageID, chatID).Scan(
		&msg.ID, &msg.ChatID, &msg.TopicID, &msg.SenderID, &msg.SenderName, &msg.ClientMsgID, &msg.ReplyToID,
		&msg.Body, &msg.Kind, &metaRaw, &msg.CreatedAt, &msg.EditedAt, &msg.DeletedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrMessageNotFound
		}
		return nil, fmt.Errorf("store: get message for edit: %w", err)
	}

	if msg.SenderID != userID {
		return nil, ErrForbidden
	}
	if msg.DeletedAt != nil {
		return nil, ErrCannotEdit
	}
	if msg.Kind != MsgKindText && msg.Kind != "file" {
		return nil, ErrCannotEdit
	}

	cleanBody := strings.TrimSpace(newBody)
	if cleanBody == "" {
		return nil, errors.New("empty_body")
	}

	var editedAt time.Time
	err = s.pool.QueryRow(ctx, `
		UPDATE messages
		SET body = $1, edited_at = NOW()
		WHERE id = $2 AND chat_id = $3
		RETURNING edited_at
	`, cleanBody, messageID, chatID).Scan(&editedAt)
	if err != nil {
		return nil, fmt.Errorf("store: update message body: %w", err)
	}

	msg.Body = cleanBody
	msg.EditedAt = &editedAt
	if len(metaRaw) > 0 {
		_ = json.Unmarshal(metaRaw, &msg.Metadata)
	}

	if msg.ReplyToID != nil && *msg.ReplyToID > 0 {
		var r ReplyPreview
		if rErr := s.pool.QueryRow(ctx, `
			SELECT id, sender_id, sender_name, body
			FROM messages WHERE id = $1 AND chat_id = $2 AND deleted_at IS NULL
		`, *msg.ReplyToID, msg.ChatID).Scan(&r.ID, &r.SenderID, &r.SenderName, &r.Body); rErr == nil {
			msg.ReplyTo = &r
		}
	}

	attRows, aErr := s.pool.Query(ctx, `
		SELECT id, message_id, chat_id, file_name, file_size, content_type, storage_path, sha256_hex, created_at
		FROM attachments WHERE message_id = $1
	`, msg.ID)
	if aErr == nil {
		defer attRows.Close()
		for attRows.Next() {
			var a Attachment
			if scanErr := attRows.Scan(&a.ID, &a.MessageID, &a.ChatID, &a.FileName, &a.FileSize, &a.ContentType, &a.StoragePath, &a.SHA256Hex, &a.CreatedAt); scanErr == nil {
				msg.Attachments = append(msg.Attachments, a)
			}
		}
	}

	return &msg, nil
}

// UpdateReadPointer смещает High-Water Mark указатель прочтения (только вперёд!).
func (s *Store) UpdateReadPointer(ctx context.Context, chatID uuid.UUID, topicID int64, userID string, lastReadID int64) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO topic_participants (chat_id, topic_id, user_id, last_read_message_id, last_read_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (chat_id, topic_id, user_id) DO UPDATE
		SET last_read_message_id = GREATEST(topic_participants.last_read_message_id, EXCLUDED.last_read_message_id),
		    last_read_at = NOW()
	`, chatID, topicID, userID, lastReadID)
	return err
}

// CanAccessChat проверяет права пользователя на чтение/запись в чат.
func (s *Store) CanAccessChat(ctx context.Context, chatID uuid.UUID, userID string, groups []string, dept, role string) (bool, string, error) {
	if role == "chat_admin" || role == "admin" || role == "superadmin" {
		return true, MemberRoleAdmin, nil
	}

	// Проверяем прямое членство в чате
	var memberRole string
	err := s.pool.QueryRow(ctx, `SELECT role FROM chat_members WHERE chat_id = $1 AND user_id = $2`, chatID, userID).Scan(&memberRole)
	if err == nil {
		if (role == "moderator" || role == "operator") && memberRole == MemberRoleMember {
			return true, MemberRoleModerator, nil
		}
		return true, memberRole, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, "", err
	}

	// Проверяем правила доступа (AD-группы, отдел)
	var canWrite, isMod bool
	err = s.pool.QueryRow(ctx, `
		SELECT bool_or(can_write), bool_or(is_moderator)
		FROM group_access_rules
		WHERE chat_id = $1 AND (
			(rule_type = 'ad_group' AND target_name = ANY($2))
			OR (rule_type = 'department' AND target_name = $3)
			OR (rule_type = 'user' AND target_name = $4)
		)
	`, chatID, groups, dept, userID).Scan(&canWrite, &isMod)
	if err == nil {
		effective := MemberRoleMember
		if isMod || role == "moderator" || role == "operator" {
			effective = MemberRoleModerator
		} else if !canWrite {
			effective = "viewer"
		}
		return true, effective, nil
	}

	return false, "", nil
}

// CreateCallSession создаёт сессию WebRTC звонка.
func (s *Store) CreateCallSession(ctx context.Context, call *CallSession) error {
	if call.ID == uuid.Nil {
		call.ID = uuid.New()
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO call_sessions (id, chat_id, caller_user_id, callee_user_id, status, is_recorded, recorder_session_id, is_video, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW())
		RETURNING created_at
	`, call.ID, call.ChatID, call.CallerUserID, call.CalleeUserID, call.Status, call.IsRecorded, call.RecorderSessionID, call.IsVideo).
		Scan(&call.CreatedAt)
	return err
}

// GetCallSession возвращает сессию WebRTC звонка по ID.
func (s *Store) GetCallSession(ctx context.Context, callID uuid.UUID) (*CallSession, error) {
	var c CallSession
	err := s.pool.QueryRow(ctx, `
		SELECT id, chat_id, caller_user_id, callee_user_id, status, is_recorded, recorder_session_id, started_at, ended_at, created_at, is_video, recording_actor
		FROM call_sessions WHERE id = $1
	`, callID).Scan(&c.ID, &c.ChatID, &c.CallerUserID, &c.CalleeUserID, &c.Status, &c.IsRecorded, &c.RecorderSessionID, &c.StartedAt, &c.EndedAt, &c.CreatedAt, &c.IsVideo, &c.RecordingActor)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

var ErrCallEnded = errors.New("call already ended")

// FinishCallSession closes an existing session once and returns any active recording.
func (s *Store) FinishCallSession(ctx context.Context, id uuid.UUID, status string) (bool, *uuid.UUID, error) {
	var recordingID *uuid.UUID
	err := s.pool.QueryRow(ctx, `
		UPDATE call_sessions SET status=$2, ended_at=COALESCE(ended_at,NOW())
		WHERE id=$1 AND status NOT IN ('ended','missed','rejected')
		RETURNING CASE WHEN is_recorded THEN COALESCE(recorder_session_id,id) END
	`, id, status).Scan(&recordingID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	return err == nil, recordingID, err
}

func (s *Store) UpdateCallStatus(ctx context.Context, id uuid.UUID, status string) error {
	result, err := s.pool.Exec(ctx, `
		UPDATE call_sessions SET status=$2::varchar,
			started_at=CASE WHEN $2::varchar='active' THEN COALESCE(started_at, NOW()) ELSE started_at END
		WHERE id=$1 AND status NOT IN ('ended','missed','rejected')
	`, id, status)
	if err == nil && result.RowsAffected() == 0 {
		return ErrCallEnded
	}
	return err
}

// PrepareCallRecording reserves an interval without authorizing media. Repeated
// starts of a running recording return its current ID without opening a new one.
func (s *Store) PrepareCallRecording(ctx context.Context, callID uuid.UUID) (uuid.UUID, bool, error) {
	var id uuid.UUID
	var active bool
	err := s.pool.QueryRow(ctx, `
		UPDATE call_sessions SET recorder_session_id=CASE
			WHEN recorder_session_id IS NULL THEN id
			WHEN is_recorded THEN recorder_session_id
			ELSE $2 END
		WHERE id=$1 AND status='active'
		RETURNING recorder_session_id, is_recorded
	`, callID, uuid.New()).Scan(&id, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, ErrCallEnded
	}
	return id, active, err
}

// ConfirmCallRecording cannot revive an interval cancelled during the Core request.
func (s *Store) ConfirmCallRecording(ctx context.Context, callID, id uuid.UUID, actor string, video bool) error {
	res, err := s.pool.Exec(ctx, `
		UPDATE call_sessions SET is_recorded=true, recording_actor=$3, is_video=is_video OR $4
		WHERE id=$1 AND status='active' AND recorder_session_id=$2
	`, callID, id, actor, video)
	if err == nil && res.RowsAffected() == 0 {
		return ErrCallEnded
	}
	return err
}

func (s *Store) StopCallRecording(ctx context.Context, callID uuid.UUID) (*uuid.UUID, error) {
	var id *uuid.UUID
	// Rotate a pending reservation, so a late success cannot enable it.
	err := s.pool.QueryRow(ctx, `
		WITH prior AS (
			SELECT id, recorder_session_id, is_recorded FROM call_sessions
			WHERE id=$1 AND status='active' FOR UPDATE
		)
		UPDATE call_sessions c SET is_recorded=false, recorder_session_id=CASE
			WHEN prior.is_recorded OR prior.recorder_session_id IS NULL THEN prior.recorder_session_id
			ELSE $2 END
		FROM prior WHERE c.id=prior.id
		RETURNING CASE WHEN prior.is_recorded THEN prior.recorder_session_id END
	`, callID, uuid.New()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrCallEnded
	}
	return id, err
}

func (s *Store) GetActiveCallRecording(ctx context.Context, id uuid.UUID, userID string) (*CallSession, error) {
	var call CallSession
	err := s.pool.QueryRow(ctx, `
		SELECT id, caller_user_id, callee_user_id, recorder_session_id, is_video, recording_actor
		FROM call_sessions
		WHERE recorder_session_id=$1 AND status='active' AND is_recorded
			AND $2 IN (caller_user_id, callee_user_id)
	`, id, userID).Scan(&call.ID, &call.CallerUserID, &call.CalleeUserID, &call.RecorderSessionID, &call.IsVideo, &call.RecordingActor)
	if err != nil {
		return nil, err
	}
	return &call, nil
}

// SaveAttachment сохраняет метаданные файла вложения.
func (s *Store) SaveAttachment(ctx context.Context, att *Attachment) error {
	if att.ID == uuid.Nil {
		att.ID = uuid.New()
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO attachments (id, message_id, chat_id, file_name, file_size, content_type, storage_path, sha256_hex, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW())
		RETURNING created_at
	`, att.ID, att.MessageID, att.ChatID, att.FileName, att.FileSize, att.ContentType, att.StoragePath, att.SHA256Hex).
		Scan(&att.CreatedAt)
	return err
}

// GetAttachment возвращает вложение по ID.
func (s *Store) GetAttachment(ctx context.Context, id uuid.UUID) (*Attachment, error) {
	var a Attachment
	err := s.pool.QueryRow(ctx, `
		SELECT id, message_id, chat_id, file_name, file_size, content_type, storage_path, sha256_hex, created_at
		FROM attachments a
		WHERE a.id = $1
		  AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.id = a.message_id AND m.deleted_at IS NOT NULL)
	`, id).Scan(&a.ID, &a.MessageID, &a.ChatID, &a.FileName, &a.FileSize, &a.ContentType, &a.StoragePath, &a.SHA256Hex, &a.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// GetSetting читает настройку из таблицы chat_settings.
func (s *Store) GetSetting(ctx context.Context, key string, out any) error {
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT value FROM chat_settings WHERE key = $1`, key).Scan(&raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// SetSetting записывает настройку в таблицу chat_settings (Zero-ENV).
func (s *Store) SetSetting(ctx context.Context, key string, val any) error {
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO chat_settings (key, value, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (key) DO UPDATE
		SET value = EXCLUDED.value, updated_at = NOW()
	`, key, raw)
	return err
}

// ListChatMembers возвращает список всех участников чата с ролями
func (s *Store) ListChatMembers(ctx context.Context, chatID uuid.UUID) ([]ChatMember, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT chat_id, user_id, COALESCE(display_name, ''), role, joined_at
		FROM chat_members
		WHERE chat_id = $1
		ORDER BY role = 'admin' DESC, role = 'moderator' DESC, joined_at ASC
	`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var members []ChatMember
	for rows.Next() {
		var m ChatMember
		if err := rows.Scan(&m.ChatID, &m.UserID, &m.DisplayName, &m.Role, &m.JoinedAt); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	if members == nil {
		members = []ChatMember{}
	}
	return members, rows.Err()
}

// AddOrUpdateChatMember добавляет участника или обновляет его роль и отображаемое имя
func (s *Store) AddOrUpdateChatMember(ctx context.Context, chatID uuid.UUID, userID, displayName, role string) error {
	if role == "" {
		role = MemberRoleMember
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO chat_members (chat_id, user_id, display_name, role, joined_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (chat_id, user_id) DO UPDATE
		SET role = EXCLUDED.role,
		    display_name = CASE WHEN EXCLUDED.display_name <> '' THEN EXCLUDED.display_name ELSE chat_members.display_name END
	`, chatID, userID, displayName, role)
	return err
}

// RemoveChatMember удаляет участника из чата
func (s *Store) RemoveChatMember(ctx context.Context, chatID uuid.UUID, userID string) error {
	_, err := s.pool.Exec(ctx, `
		DELETE FROM chat_members
		WHERE chat_id = $1 AND user_id = $2
	`, chatID, userID)
	return err
}

// ListMissedMessagesForUser возвращает список пропущенных сообщений с id > sinceID для чатов пользователя
func (s *Store) ListMissedMessagesForUser(ctx context.Context, userID string, groups []string, dept, role string, sinceID int64, limit int) ([]Message, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	isAdmin := role == "chat_admin" || role == "admin" || role == "superadmin"

	query := `
		SELECT m.id, m.chat_id, m.topic_id, m.sender_id, m.sender_name, m.client_msg_id, m.reply_to_id, m.body, m.kind, m.secret_ttl_seconds, m.secret_read_at, m.metadata, m.created_at, m.edited_at, m.deleted_at,
		       r.id, r.sender_id, r.sender_name, r.body
		FROM messages m
		JOIN chats c ON c.id = m.chat_id
		LEFT JOIN messages r ON m.reply_to_id = r.id AND r.deleted_at IS NULL
		WHERE m.id > $1
		  AND m.deleted_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM message_deletions md WHERE md.message_id = m.id AND md.user_id = $2)
		  AND c.is_archived = FALSE
		  AND (
		      $3 = TRUE
		      OR EXISTS (SELECT 1 FROM chat_members cm WHERE cm.chat_id = c.id AND cm.user_id = $2)
		      OR EXISTS (
		          SELECT 1 FROM group_access_rules gar
		          WHERE gar.chat_id = c.id AND (
		              (gar.rule_type = 'ad_group' AND gar.target_name = ANY($4))
		              OR (gar.rule_type = 'department' AND gar.target_name = $5)
		              OR (gar.rule_type = 'user' AND gar.target_name = $2)
		          )
		      )
		  )
		ORDER BY m.id ASC
		LIMIT $6
	`

	rows, err := s.pool.Query(ctx, query, sinceID, userID, isAdmin, groups, dept, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []Message
	var msgIDs []int64
	for rows.Next() {
		var m Message
		var metaRaw []byte
		var rID *int64
		var rSenderID, rSenderName, rBody *string
		if err := rows.Scan(
			&m.ID, &m.ChatID, &m.TopicID, &m.SenderID, &m.SenderName, &m.ClientMsgID, &m.ReplyToID,
			&m.Body, &m.Kind, &m.SecretTTLSeconds, &m.SecretReadAt, &metaRaw, &m.CreatedAt, &m.EditedAt, &m.DeletedAt,
			&rID, &rSenderID, &rSenderName, &rBody,
		); err != nil {
			return nil, err
		}
		if len(metaRaw) > 0 {
			_ = json.Unmarshal(metaRaw, &m.Metadata)
		}
		if rID != nil {
			m.ReplyTo = &ReplyPreview{
				ID:         *rID,
				SenderID:   derefString(rSenderID),
				SenderName: derefString(rSenderName),
				Body:       derefString(rBody),
			}
		}
		msgs = append(msgs, m)
		msgIDs = append(msgIDs, m.ID)
	}

	if len(msgIDs) > 0 {
		attRows, aErr := s.pool.Query(ctx, `
			SELECT id, message_id, chat_id, file_name, file_size, content_type, storage_path, sha256_hex, created_at
			FROM attachments
			WHERE message_id = ANY($1)
		`, msgIDs)
		if aErr == nil {
			defer attRows.Close()
			attsByMsg := make(map[int64][]Attachment)
			for attRows.Next() {
				var a Attachment
				if err := attRows.Scan(&a.ID, &a.MessageID, &a.ChatID, &a.FileName, &a.FileSize, &a.ContentType, &a.StoragePath, &a.SHA256Hex, &a.CreatedAt); err == nil {
					if a.MessageID != nil {
						attsByMsg[*a.MessageID] = append(attsByMsg[*a.MessageID], a)
					}
				}
			}
			for i := range msgs {
				msgs[i].Attachments = attsByMsg[msgs[i].ID]
			}
		}
	}

	if msgs == nil {
		msgs = []Message{}
	}
	return msgs, rows.Err()
}

func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}

// GetUserPresence возвращает сохранённый статус пользователя.
func (s *Store) GetUserPresence(ctx context.Context, userID string) (*UserPresence, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("store: nil pool")
	}
	var p UserPresence
	err := s.pool.QueryRow(ctx, `
		SELECT user_id, status, status_text, updated_at
		FROM user_presence
		WHERE user_id = $1
	`, userID).Scan(&p.UserID, &p.Status, &p.StatusText, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return &UserPresence{
			UserID:    userID,
			Status:    "online",
			UpdatedAt: time.Now().UTC(),
		}, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// SetUserPresence обновляет или вставляет статус пользователя.
func (s *Store) SetUserPresence(ctx context.Context, userID, status, statusText string) (*UserPresence, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("store: nil pool")
	}
	status = strings.TrimSpace(status)
	if status == "" {
		status = "online"
	}
	now := time.Now().UTC()
	var p UserPresence
	err := s.pool.QueryRow(ctx, `
		INSERT INTO user_presence (user_id, status, status_text, updated_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (user_id) DO UPDATE
		SET status = EXCLUDED.status,
		    status_text = EXCLUDED.status_text,
		    updated_at = EXCLUDED.updated_at
		RETURNING user_id, status, status_text, updated_at
	`, userID, status, strings.TrimSpace(statusText), now).Scan(&p.UserID, &p.Status, &p.StatusText, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ListUserPresences загружает все сохранённые пользовательские статусы.
func (s *Store) ListUserPresences(ctx context.Context) (map[string]*UserPresence, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("store: nil pool")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT user_id, status, status_text, updated_at
		FROM user_presence
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]*UserPresence)
	for rows.Next() {
		var p UserPresence
		if err := rows.Scan(&p.UserID, &p.Status, &p.StatusText, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out[p.UserID] = &p
	}
	return out, rows.Err()
}

// GetChatMemberUserIDs возвращает список идентификаторов всех участников чата.
func (s *Store) GetChatMemberUserIDs(ctx context.Context, chatID uuid.UUID) ([]string, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("store: nil pool")
	}
	rows, err := s.pool.Query(ctx, `SELECT user_id FROM chat_members WHERE chat_id = $1`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var members []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		members = append(members, uid)
	}
	return members, rows.Err()
}

// GetUsersWithUnreadMessages возвращает список пользователей с непрочитанными сообщениями и сниппетом последнего сообщения.
func (s *Store) GetUsersWithUnreadMessages(ctx context.Context) ([]UnreadUserSummary, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("store: nil pool")
	}

	query := `
		SELECT 
		    cm.user_id,
		    COUNT(m.id) AS total_unread,
		    COUNT(DISTINCT m.chat_id) AS chats_count,
		    COALESCE(MAX(m.id), 0) AS max_message_id,
		    COALESCE(MAX(m.created_at), NOW()) AS last_message_at
		FROM chat_members cm
		JOIN chats c ON c.id = cm.chat_id AND c.is_archived = FALSE
		JOIN messages m ON m.chat_id = c.id AND m.deleted_at IS NULL AND m.sender_id != cm.user_id
		LEFT JOIN topic_participants tp ON tp.chat_id = m.chat_id AND tp.topic_id = m.topic_id AND tp.user_id = cm.user_id
		WHERE m.id > COALESCE(tp.last_read_message_id, 0)
		GROUP BY cm.user_id
		HAVING COUNT(m.id) > 0
	`

	rows, err := s.pool.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var summaries []UnreadUserSummary
	for rows.Next() {
		var u UnreadUserSummary
		if err := rows.Scan(&u.UserID, &u.TotalUnread, &u.ChatsCount, &u.MaxMessageID, &u.LastMessageAt); err != nil {
			return nil, err
		}
		summaries = append(summaries, u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Дополняем сниппетом последнего сообщения
	for i := range summaries {
		if summaries[i].MaxMessageID <= 0 {
			continue
		}
		var chatID uuid.UUID
		var chatTitle, senderName, body string
		snippetQuery := `
			SELECT m.chat_id,
			       CASE 
			           WHEN c.kind = 'direct' THEN COALESCE(
			               NULLIF((SELECT cm_peer.display_name FROM chat_members cm_peer WHERE cm_peer.chat_id = c.id AND cm_peer.user_id != $2 LIMIT 1), ''),
			               NULLIF((SELECT cm_peer.user_id FROM chat_members cm_peer WHERE cm_peer.chat_id = c.id AND cm_peer.user_id != $2 LIMIT 1), ''),
			               c.title
			           )
			           ELSE c.title 
			       END AS chat_title,
			       m.sender_name,
			       m.body
			FROM messages m
			JOIN chats c ON c.id = m.chat_id
			WHERE m.id = $1
		`
		sErr := s.pool.QueryRow(ctx, snippetQuery, summaries[i].MaxMessageID, summaries[i].UserID).
			Scan(&chatID, &chatTitle, &senderName, &body)
		if sErr == nil {
			summaries[i].ChatID = chatID
			summaries[i].ChatTitle = chatTitle
			summaries[i].SenderName = senderName
			summaries[i].MessageBody = body
		}
	}

	return summaries, nil
}
