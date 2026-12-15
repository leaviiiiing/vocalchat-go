package ws

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/leaviiiiing/vocalchat-go/internal/application"
)

const (
	// audioHeaderBytes 二进制音频帧的帧头长度：4 字节大端句序号。
	audioHeaderBytes = 4
	// audioFrameMs 每个二进制帧承载的音频时长。拆成小帧而不是整句一帧，
	// 是为了以后 TTS 能边合成边下发时，客户端不必等整句到齐。
	audioFrameMs = 20
	// outQueueSize 下行队列长度。留得宽一些：一轮回答的音频按帧下发时事件量不小。
	outQueueSize = 256
	// writeWait 单次写出的期限：客户端长时间不读时让写协程失败退出，而不是永远卡着。
	writeWait = 10 * time.Second
)

type Server struct {
	pipeline *application.Pipeline
	up       websocket.Upgrader
}

func NewServer(p *application.Pipeline) *Server {
	return &Server{
		pipeline: p,
		up: websocket.Upgrader{
			CheckOrigin: func(*http.Request) bool { return true }, // MVP 放开跨域，接入认证后收紧
		},
	}
}

// conn 一条 WebSocket 连接上的状态。
//
// gorilla 要求一条连接同一时刻只有一个读者、一个写者：读在 Handle 所在协程的 readLoop
// 里串行进行，写全部收敛到 writeLoop。muted 只有读循环会读写，seq 只有写循环会读写，
// 所以都不需要加锁。
type conn struct {
	ws    *websocket.Conn
	sess  *application.VoiceSession
	muted bool
	seq   int64 // 已写出的事件序号
}

// Handle 处理 /ws/chat 升级。MVP 用 query 参数标识用户（?user=alice），
// 接入 JWT 认证后替换为握手拦截器校验（对齐 Java 版的 FrontEndWebSocketInterceptor）。
func (s *Server) Handle(c *gin.Context) {
	userID := c.Query("user")
	if userID == "" {
		userID = "anonymous"
	}

	socket, err := s.up.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	cn := &conn{ws: socket}

	// out 由本函数创建并交给 pipeline 投递事件、writeLoop 负责写出，但从不 close：
	// 会话结束时生产者会经 Done() 察觉并停止投递，队列随连接一起被回收。
	// 不关闭也就不存在"向已关闭的 channel 发送"的风险。
	out := make(chan application.PipelineEvent, outQueueSize)
	cn.sess = s.pipeline.Open(userID, out)
	writerDone := make(chan struct{})
	go s.writeLoop(cn, out, writerDone)

	defer func() {
		s.pipeline.Close(cn.sess)
		<-writerDone // 等写协程把队列里的事件（如 voice.session.ended）送完，再关连接
		_ = socket.Close()
	}()

	cn.sess.Push(application.PipelineEvent{
		Type:   EvSessionStarted,
		Fields: map[string]any{"sessionId": cn.sess.ID, "userId": userID},
	})
	s.readLoop(cn)
}

// readLoop 读循环：Text 帧 = 命令，Binary 帧 = 音频。
// ping/pong/close 等控制帧由 gorilla 在 ReadMessage 内部自行应答，不会出现在这里。
func (s *Server) readLoop(cn *conn) {
	for {
		messageType, data, err := cn.ws.ReadMessage()
		if err != nil {
			return // 对端断开或连接出错，收尾交给 Handle
		}
		switch messageType {
		case websocket.TextMessage:
			var cmd Command
			if err := json.Unmarshal(data, &cmd); err != nil {
				s.reply(cn, EvError, map[string]any{"code": "INVALID_JSON", "message": "消息格式错误"})
				continue
			}
			if !s.handleCommand(cn, cmd) {
				return // 客户端主动离开
			}
		case websocket.BinaryMessage:
			if !cn.muted {
				s.pipeline.FeedAudio(cn.sess, data)
			}
		}
	}
}

// handleCommand 处理一条客户端命令；返回 false 表示连接应当结束（客户端主动离开）。
func (s *Server) handleCommand(cn *conn, cmd Command) bool {
	switch cmd.Command {
	case CmdSessionJoin:
		s.reply(cn, EvSessionStarted, map[string]any{"sessionId": cn.sess.ID, "seq": cmd.Seq})

	case CmdTextInput:
		text, err := decodeText(cmd.Payload)
		if err != nil {
			s.reply(cn, EvError, map[string]any{"code": "INVALID_PAYLOAD", "message": err.Error()})
			return true
		}
		if text == "" {
			s.reply(cn, EvError, map[string]any{"code": "EMPTY_TEXT", "message": "text 不能为空"})
			return true
		}
		s.pipeline.FeedText(cn.sess, text)

	case CmdInterrupt:
		s.pipeline.Interrupt(cn.sess)

	case CmdMute:
		cn.muted = true
		s.reply(cn, EvMuted, nil)

	case CmdUnmute:
		cn.muted = false
		s.reply(cn, EvUnmuted, nil)

	case CmdSessionLeave:
		s.reply(cn, EvSessionEnded, map[string]any{"reason": "user_left"})
		// 不在这里关连接：voice.session.ended 还在队列里，等写协程送出去后由 Handle 统一收尾
		return false

	default:
		s.reply(cn, EvError, map[string]any{"code": "UNKNOWN_COMMAND", "message": "未知命令: " + cmd.Command})
	}
	return true
}

// decodeText 解析 voice.text_input 的 payload：{"text": "要说的话"}。
func decodeText(raw json.RawMessage) (string, error) {
	var payload struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", errors.New(`payload 应为 JSON 对象，例如 {"text":"你好"}`)
	}
	return strings.TrimSpace(payload.Text), nil
}

// reply 对一条命令作出应答：排进会话的下行队列，由写协程按序写出。
func (s *Server) reply(cn *conn, event string, payload map[string]any) {
	cn.sess.Push(application.PipelineEvent{Type: event, Fields: payload})
}

// writeLoop 是这条连接上唯一的写者：把管线事件按序写成协议 Event 或二进制音频帧。
// 事件序号也在这里递增，所以客户端看到的 seq 严格递增、与到达顺序一致。
func (s *Server) writeLoop(cn *conn, out <-chan application.PipelineEvent, done chan<- struct{}) {
	defer close(done)

	closeAfterDrain := false // 客户端主动离开：写完后回一个正常的关闭帧，而不是直接断开
	write := func(ev application.PipelineEvent) bool {
		if ev.Type == EvSessionEnded {
			closeAfterDrain = true
		}
		return s.writeEvent(cn, ev)
	}
	for {
		var ev application.PipelineEvent
		select {
		case ev = <-out:
			if !write(ev) {
				return
			}
		case <-cn.sess.Done():
			// 会话已结束：把队列里已有的事件写完再退出
			for {
				select {
				case ev = <-out:
				default:
					if closeAfterDrain {
						_ = cn.ws.WriteControl(websocket.CloseMessage,
							websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
							time.Now().Add(writeWait))
					}
					return
				}
				if !write(ev) {
					return
				}
			}
		}
	}
}

// writeEvent 写出一条管线事件：音频走二进制帧，其余转成 JSON Event。
func (s *Server) writeEvent(cn *conn, ev application.PipelineEvent) bool {
	if ev.Audio != nil {
		return s.writeAudio(cn, ev.Audio)
	}
	payload := map[string]any{"data": ev.Data}
	for k, v := range ev.Fields {
		payload[k] = v
	}
	cn.seq++
	return s.writeJSON(cn, Event{Event: ev.Type, Seq: cn.seq, Payload: payload})
}

// writeAudio 把一段音频拆成固定时长的二进制帧写出。
//
// 帧格式：[4 字节大端句序号][PCM s16le 单声道]。
func (s *Server) writeAudio(cn *conn, a *application.AudioChunk) bool {
	frameBytes := a.SampleRate * 2 * audioFrameMs / 1000 // s16le：每个采样点 2 字节
	if frameBytes <= 0 {
		return true // pipeline 不会下发采样率非法的音频，这里只是兜底
	}
	for start := 0; start < len(a.PCM); start += frameBytes {
		end := min(start+frameBytes, len(a.PCM))
		frame := make([]byte, audioHeaderBytes, audioHeaderBytes+end-start)
		binary.BigEndian.PutUint32(frame, uint32(a.Index))
		frame = append(frame, a.PCM[start:end]...)
		if !s.writeFrame(cn, frame) {
			return false
		}
	}
	return true
}

func (s *Server) writeJSON(cn *conn, v any) bool {
	_ = cn.ws.SetWriteDeadline(time.Now().Add(writeWait))
	return cn.ws.WriteJSON(v) == nil
}

func (s *Server) writeFrame(cn *conn, data []byte) bool {
	_ = cn.ws.SetWriteDeadline(time.Now().Add(writeWait))
	return cn.ws.WriteMessage(websocket.BinaryMessage, data) == nil
}
