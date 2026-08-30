package ws

import (
	"encoding/json"
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/leaviiiiing/vocalchat-go/internal/application"
)

type Server struct {
	pipeline *application.Pipeline
	up       websocket.Upgrader

	mu    sync.Mutex
	seqs  map[*websocket.Conn]int64
	muted map[*websocket.Conn]bool
}

func NewServer(p *application.Pipeline) *Server {
	return &Server{
		pipeline: p,
		up: websocket.Upgrader{
			CheckOrigin: func(*http.Request) bool { return true }, // MVP 放开跨域，接入认证后收紧
		},
		seqs:  make(map[*websocket.Conn]int64),
		muted: make(map[*websocket.Conn]bool),
	}
}

// Handle 处理 /ws/chat 升级。MVP 用 query 参数标识用户（?user=alice），
// 接入 JWT 认证后替换为握手拦截器校验（对齐 Java 版的 FrontEndWebSocketInterceptor）。
func (s *Server) Handle(c *gin.Context) {
	userID := c.Query("user")
	if userID == "" {
		userID = "anonymous"
	}

	conn, err := s.up.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}

	s.mu.Lock()
	s.seqs[conn] = 0
	s.muted[conn] = false
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.seqs, conn)
		delete(s.muted, conn)
		s.mu.Unlock()
		_ = conn.Close()
	}()

	out := make(chan application.PipelineEvent, 16)
	sess := s.pipeline.Open(userID, out)
	defer s.pipeline.Close(sess)

	// gorilla 要求单写者：所有写操作收敛到 writePump + writeMu。
	go s.writePump(conn, out)

	s.outEvent(conn, EvSessionStarted, map[string]any{"sessionId": sess.ID, "userId": userID})
	s.readPump(conn, sess)
}

// writePump 把管线事件序列化为协议 Event 写出。
func (s *Server) writePump(conn *websocket.Conn, out <-chan application.PipelineEvent) {
	for ev := range out {
		payload := map[string]any{"data": ev.Data}
		if ev.Audio != nil {
			payload["audioBytes"] = len(ev.Audio)
		}
		s.writeJSON(conn, Event{Event: ev.Type, Seq: s.nextSeq(conn), Payload: payload})
	}
}

// readPump 读循环：Text 帧 = 命令，Binary 帧 = 音频。
func (s *Server) readPump(conn *websocket.Conn, sess *application.VoiceSession) {
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		switch mt {
		case websocket.TextMessage:
			var cmd Command
			if err := json.Unmarshal(data, &cmd); err != nil {
				s.outEvent(conn, EvError, map[string]any{"code": "INVALID_JSON", "message": "消息格式错误"})
				continue
			}
			s.handleCommand(conn, sess, cmd)
		case websocket.BinaryMessage:
			if s.isMuted(conn) {
				continue
			}
			s.pipeline.FeedAudio(sess, data)
		case websocket.PingMessage:
			s.writeJSON(conn, Event{Event: "pong"})
		}
	}
}

func (s *Server) handleCommand(conn *websocket.Conn, sess *application.VoiceSession, cmd Command) {
	switch cmd.Command {
	case CmdSessionJoin:
		s.outEvent(conn, EvSessionStarted, map[string]any{"sessionId": sess.ID, "seq": cmd.Seq})
	case CmdSessionLeave:
		s.outEvent(conn, EvSessionEnded, map[string]any{"reason": "user_left"})
		_ = conn.Close() // 读循环随之退出，资源在 defer 中释放
	case CmdInterrupt:
		s.pipeline.Interrupt(sess)
	case CmdMute:
		s.setMuted(conn, true)
		s.outEvent(conn, EvMuted, nil)
	case CmdUnmute:
		s.setMuted(conn, false)
		s.outEvent(conn, EvUnmuted, nil)
	default:
		s.outEvent(conn, EvError, map[string]any{"code": "UNKNOWN_COMMAND", "message": "未知命令: " + cmd.Command})
	}
}

func (s *Server) outEvent(conn *websocket.Conn, name string, payload any) {
	s.writeJSON(conn, Event{Event: name, Seq: s.nextSeq(conn), Payload: payload})
}

func (s *Server) writeJSON(conn *websocket.Conn, v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = conn.WriteJSON(v)
}

func (s *Server) nextSeq(conn *websocket.Conn) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seqs[conn]++
	return s.seqs[conn]
}

func (s *Server) isMuted(conn *websocket.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.muted[conn]
}

func (s *Server) setMuted(conn *websocket.Conn, v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.muted[conn] = v
}
