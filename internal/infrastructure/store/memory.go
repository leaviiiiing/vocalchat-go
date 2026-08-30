// Package store 存储实现。MVP 只提供内存实现（重启即失），
// 后续接 MySQL/Redis 时新增实现并替换 main 中的注入即可。
package store

import (
	"sync"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
)

type MemoryDialogueStore struct {
	mu       sync.RWMutex
	dialogues map[string][]domain.Message
}

func NewMemoryDialogueStore() *MemoryDialogueStore {
	return &MemoryDialogueStore{dialogues: make(map[string][]domain.Message)}
}

func (s *MemoryDialogueStore) Append(userID string, msgs ...domain.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dialogues[userID] = append(s.dialogues[userID], msgs...)
}

func (s *MemoryDialogueStore) History(userID string) []domain.Message {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]domain.Message(nil), s.dialogues[userID]...)
}

func (s *MemoryDialogueStore) Reset(userID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.dialogues, userID)
}
