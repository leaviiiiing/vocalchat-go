package store

import (
	"path/filepath"
	"testing"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
)

func TestSQLiteDialogueStore(t *testing.T) {
	s, err := NewSQLiteDialogueStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	s.Append("alice",
		domain.Message{Role: domain.RoleUser, Content: "你好"},
		domain.Message{Role: domain.RoleAssistant, Content: "你好呀"},
	)

	hist := s.History("alice")
	if len(hist) != 2 {
		t.Fatalf("history len = %d, want 2", len(hist))
	}
	if hist[0].Content != "你好" || hist[1].Role != domain.RoleAssistant {
		t.Fatalf("history = %+v", hist)
	}
	if len(s.History("nobody")) != 0 {
		t.Fatal("nobody 不应有历史")
	}

	s.Reset("alice")
	if len(s.History("alice")) != 0 {
		t.Fatal("reset 后应为空")
	}
}
