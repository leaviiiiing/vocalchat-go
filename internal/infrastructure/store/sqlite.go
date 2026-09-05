package store

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite" // 纯 Go 的 SQLite 驱动，无 CGO，开箱即编译

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
)

// SQLiteDialogueStore 基于 SQLite 单文件的会话历史存储：
// 零部署本地持久化，重启不丢数据；与内存实现同一接口，装配时二选一。
type SQLiteDialogueStore struct {
	db *sql.DB
}

// NewSQLiteDialogueStore 打开（不存在则创建）指定路径的 SQLite 数据库并建表。
func NewSQLiteDialogueStore(path string) (*SQLiteDialogueStore, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS dialogues (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id      TEXT NOT NULL,
			role         TEXT NOT NULL,
			content      TEXT NOT NULL,
			tool_call_id TEXT NOT NULL DEFAULT ''
		)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init sqlite schema: %w", err)
	}
	if _, err := db.Exec(
		`CREATE INDEX IF NOT EXISTS idx_dialogues_user ON dialogues(user_id, id)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init sqlite index: %w", err)
	}
	return &SQLiteDialogueStore{db: db}, nil
}

// Append 逐条插入消息。接口无 error 返回，失败静默忽略（MVP 取舍；
// 生产实现应记录日志或返回错误）。
func (s *SQLiteDialogueStore) Append(userID string, msgs ...domain.Message) {
	for _, m := range msgs {
		_, _ = s.db.Exec(
			"INSERT INTO dialogues(user_id, role, content, tool_call_id) VALUES(?,?,?,?)",
			userID, string(m.Role), m.Content, m.ToolCallID,
		)
	}
}

// History 按插入顺序返回该用户全部历史。
func (s *SQLiteDialogueStore) History(userID string) []domain.Message {
	rows, err := s.db.Query(
		"SELECT role, content, tool_call_id FROM dialogues WHERE user_id=? ORDER BY id", userID)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []domain.Message
	for rows.Next() {
		var m domain.Message
		var role string
		if err := rows.Scan(&role, &m.Content, &m.ToolCallID); err != nil {
			continue
		}
		m.Role = domain.Role(role)
		out = append(out, m)
	}
	return out
}

// Reset 清空该用户的历史。
func (s *SQLiteDialogueStore) Reset(userID string) {
	_, _ = s.db.Exec("DELETE FROM dialogues WHERE user_id=?", userID)
}

// Close 关闭数据库连接。
func (s *SQLiteDialogueStore) Close() error {
	return s.db.Close()
}
