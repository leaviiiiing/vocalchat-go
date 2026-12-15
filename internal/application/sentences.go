package application

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// 分句阈值（按 rune 计）。
const (
	// sentenceMinRunes 短于此不切：过短的片段（"好的!"、"3.14"）并入下一句。
	sentenceMinRunes = 6
	// sentenceMaxRunes 超过则强制断句，控制单次 TTS 的等待时间与整段文本长度。
	sentenceMaxRunes = 48
)

var (
	// sentenceEnd 句末标点：出现即闭合一句（ASCII 句点单独处理，见 isSentenceEnd）。
	sentenceEnd = "。！？!?；;…\n"
	// clauseEnd 句内停顿：正常不切，仅在超长时作为优先断点。
	clauseEnd = "，,、：:"
	// sentenceCloser 后引号 / 右括号：紧跟句末标点时归入本句。
	sentenceCloser = "”’」』）)]】>\"'"
)

// SentenceSplitter 把流式到达的文本增量按句切分，供逐句 TTS 使用。
//
// LLM 的正文是逐 token 到达的，句子边界要等标点到齐才能确定，所以内部维护一个
// 缓冲区：每次 Feed 追加增量并返回因此闭合的完整句子；文本送完后调用 Flush 取出
// 剩余部分。实例不做并发保护，由单协程（一轮对话）独占使用。
type SentenceSplitter struct {
	buf []rune
}

func NewSentenceSplitter() *SentenceSplitter {
	return &SentenceSplitter{}
}

// Feed 送入一段增量文本，返回因此闭合的句子；本次没有句子闭合时返回 nil。
func (s *SentenceSplitter) Feed(delta string) []string {
	s.buf = append(s.buf, []rune(delta)...)

	var out []string
	for {
		sentence, ok := s.cut()
		if !ok {
			return out
		}
		if sentence != "" {
			out = append(out, sentence)
		}
	}
}

// Flush 取出缓冲区里剩余的文本作为最后一句（没有则为空串），之后实例可继续复用。
func (s *SentenceSplitter) Flush() string {
	return s.take(len(s.buf))
}

// cut 尝试从缓冲区头部切出一句：优先在句末标点处切，超长时退而求其次。
func (s *SentenceSplitter) cut() (string, bool) {
	s.trimLeft()
	n := len(s.buf)
	if n == 0 {
		return "", false
	}

	for i := range s.buf {
		if i+1 < sentenceMinRunes || !confirmedEnd(s.buf, i) {
			continue
		}
		return s.take(closingEnd(s.buf, i+1)), true
	}
	// 上限约束的是句子正文：末尾正好是句末标点时允许它多占一个位置，
	// 否则"48 个字 + 句号"会被硬切成两句、把句号甩给下一句。
	if n <= sentenceMaxRunes || (n == sentenceMaxRunes+1 && isEndMark(s.buf[n-1])) {
		return "", false
	}
	return s.take(forceCut(s.buf)), true
}

// isEndMark 判断 r 是否是句末标点（ASCII 句点算作候选）。
func isEndMark(r rune) bool {
	return r == '.' || strings.ContainsRune(sentenceEnd, r)
}

// confirmedEnd 判断 buf[i] 能否确认为当前句子的结尾。
//
// 句末标点正好落在缓冲区末尾时先不确认：它后面可能还跟着同类标点或后引号
// （"？！"、"。"），要等下一片增量到了再一并归入本句，否则后引号会串到下一句开头。
// 文本就此结束的话，由 Flush 兜底。
//
// ASCII 句点还要结合后一个字符判断：后面紧跟字母或数字的是小数点、网址、缩写
// （3.14 / example.com / U.S.A），不是句末。
func confirmedEnd(buf []rune, i int) bool {
	if i == len(buf)-1 {
		return false
	}
	if buf[i] == '.' {
		next := buf[i+1]
		isAlnum := next < utf8.RuneSelf && (unicode.IsLetter(next) || unicode.IsDigit(next))
		return !isAlnum
	}
	return strings.ContainsRune(sentenceEnd, buf[i])
}

// closingEnd 返回以 buf[end-1] 结尾的句子应吸收到的位置：
// 紧跟其后的同类标点（"？！"）与后引号、右括号都归入本句。
func closingEnd(buf []rune, end int) int {
	for end < len(buf) &&
		(strings.ContainsRune(sentenceCloser, buf[end]) || strings.ContainsRune(sentenceEnd, buf[end])) {
		end++
	}
	return end
}

// forceCut 在超长的缓冲区里找一个折中的断点：
// 优先句内停顿标点，其次空白（避免切断英文单词），都没有才硬切。
func forceCut(buf []rune) int {
	window := buf[:sentenceMaxRunes]
	for i := len(window) - 1; i >= sentenceMinRunes; i-- {
		if strings.ContainsRune(clauseEnd, window[i]) {
			return i + 1
		}
	}
	for i := len(window) - 1; i >= sentenceMinRunes; i-- {
		if unicode.IsSpace(window[i]) {
			return i
		}
	}
	return sentenceMaxRunes
}

// trimLeft 丢掉缓冲区头部的空白，它们不计入句子长度。
func (s *SentenceSplitter) trimLeft() {
	n := 0
	for n < len(s.buf) && unicode.IsSpace(s.buf[n]) {
		n++
	}
	s.take(n)
}

// take 取出缓冲区前 n 个 rune（去除首尾空白）作为一句，剩余部分前移。
func (s *SentenceSplitter) take(n int) string {
	sentence := strings.TrimSpace(string(s.buf[:n]))
	s.buf = s.buf[:copy(s.buf, s.buf[n:])]
	return sentence
}
