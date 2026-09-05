// Package http REST/SSE 接口层。
package http

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/leaviiiiing/vocalchat-go/internal/application"
)

type Server struct {
	chat *application.ChatService
}

func New(chat *application.ChatService) *Server {
	return &Server{chat: chat}
}

func (s *Server) Register(r *gin.Engine) {
	r.Use(cors())
	r.GET("/api/health", s.health)
	r.POST("/api/chat", s.handleChat)
}

// cors 放开跨域：MVP 演示页可能从 file:// 或本地静态服务打开；
// 接入鉴权与生产部署时应收紧（限定来源域名）。
func cors() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Content-Type")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

func (s *Server) health(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

type chatRequest struct {
	UserID   string `json:"user_id"`
	Question string `json:"question"`
}

// handleChat 文本对话接口，SSE 流式返回 thinking / agent / token / done 事件。
//
//	curl -N -X POST http://127.0.0.1:8080/api/chat \
//	  -H 'Content-Type: application/json' \
//	  -d '{"user_id":"alice","question":"帮我算一下 237*48，并告诉我现在几点"}'
func (s *Server) handleChat(c *gin.Context) {
	var req chatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.UserID == "" {
		req.UserID = "anonymous"
	}
	if req.Question == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "question 不能为空"})
		return
	}

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "当前环境不支持流式输出"})
		return
	}

	send := func(ev application.ChatEvent) {
		b, _ := json.Marshal(ev)
		_, _ = io.WriteString(c.Writer, "data: "+string(b)+"\n\n")
		flusher.Flush()
	}

	answer, err := s.chat.StreamChat(c.Request.Context(), req.UserID, req.Question, send)
	if err != nil {
		send(application.ChatEvent{Type: "error", Data: err.Error()})
		return
	}
	send(application.ChatEvent{Type: "done", Data: answer})
}
