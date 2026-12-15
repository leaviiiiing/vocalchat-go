package application

import (
	"reflect"
	"strings"
	"testing"
)

// feedAll 逐片送入增量并收集闭合的句子，最后调用 Flush 收尾。
func feedAll(deltas ...string) []string {
	s := NewSentenceSplitter()
	var out []string
	for _, d := range deltas {
		out = append(out, s.Feed(d)...)
	}
	if tail := s.Flush(); tail != "" {
		out = append(out, tail)
	}
	return out
}

func TestSentenceSplitterFeed(t *testing.T) {
	tests := []struct {
		name   string
		deltas []string
		want   []string
	}{
		{
			name:   "流式多片拼成单句",
			deltas: []string{"今天天气", "很好，我们", "出去走走吧。"},
			want:   []string{"今天天气很好，我们出去走走吧。"},
		},
		{
			name:   "一片里含多句",
			deltas: []string{"这是第一句话。这是第二句话！"},
			want:   []string{"这是第一句话。", "这是第二句话！"},
		},
		{
			name:   "过短的句子并入下一句",
			deltas: []string{"是的。", "还有别的", "事情吗？"},
			want:   []string{"是的。还有别的事情吗？"},
		},
		{
			name:   "小数点不是句末",
			deltas: []string{"计算结果约为 3.", "14，请查收。"},
			want:   []string{"计算结果约为 3.14，请查收。"},
		},
		{
			name:   "ASCII 句点在片尾时等下一片再判断",
			deltas: []string{"The answer is 42.", " Next one."},
			want:   []string{"The answer is 42.", "Next one."},
		},
		{
			name:   "网址与版本号里的句点不切",
			deltas: []string{"请访问 example.com 下载，", "版本号是 v1.2.3。"},
			want:   []string{"请访问 example.com 下载，版本号是 v1.2.3。"},
		},
		{
			name:   "后引号归属前一句",
			deltas: []string{"他笑着说：\"你好啊。\"", "然后转身离开了。"},
			want:   []string{"他笑着说：\"你好啊。\"", "然后转身离开了。"},
		},
		{
			name:   "连续标点一起吸收",
			deltas: []string{"这是真的吗？！", "我也不信。"},
			want:   []string{"这是真的吗？！", "我也不信。"},
		},
		{
			name:   "换行是句子边界",
			deltas: []string{"第一行说的内容\n第二行说的内容\n"},
			want:   []string{"第一行说的内容", "第二行说的内容"},
		},
		{
			name:   "前导空白不计入句子长度",
			deltas: []string{"  好的。", "没有问题。"},
			want:   []string{"好的。没有问题。"},
		},
		{
			name:   "句号落在片尾时等下一片，后引号不串到下一句",
			deltas: []string{"他笑着说：\"你好。", "\"然后转身离开了。"},
			want:   []string{"他笑着说：\"你好。\"", "然后转身离开了。"},
		},
		{
			name:   "句号正好超过上限一个位置时不硬切",
			deltas: []string{strings.Repeat("字", 48), "。后面还有一句。"},
			want:   []string{strings.Repeat("字", 48) + "。", "后面还有一句。"},
		},
		{
			name:   "超长且无标点时硬切",
			deltas: []string{strings.Repeat("字", 60)},
			want:   []string{strings.Repeat("字", 48), strings.Repeat("字", 12)},
		},
		{
			name:   "超长时优先在逗号处断",
			deltas: []string{strings.Repeat("长", 30) + "，" + strings.Repeat("句", 30)},
			want:   []string{strings.Repeat("长", 30) + "，", strings.Repeat("句", 30)},
		},
		{
			name:   "超长时其次在空白处断，不切断英文单词",
			deltas: []string{strings.Repeat("word ", 13)},
			want:   []string{strings.Repeat("word ", 8) + "word", strings.Repeat("word ", 3) + "word"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := feedAll(tt.deltas...); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("句子 = %q\nwant  %q", got, tt.want)
			}
		})
	}
}

// TestSentenceSplitterPerFeed 验证句子在哪一片增量上闭合：
// 标点没到就不出声，标点一到立刻闭合。
func TestSentenceSplitterPerFeed(t *testing.T) {
	s := NewSentenceSplitter()

	if got := s.Feed("第一句还没说完"); got != nil {
		t.Fatalf("句末未到就切出了句子: %q", got)
	}
	if got := s.Feed("呢"); got != nil {
		t.Fatalf("句末未到就切出了句子: %q", got)
	}
	if got := s.Feed("。第二句开始了"); !reflect.DeepEqual(got, []string{"第一句还没说完呢。"}) {
		t.Fatalf("got = %q, want 第一句", got)
	}
	if got := s.Flush(); got != "第二句开始了" {
		t.Fatalf("Flush = %q, want 剩余文本", got)
	}
}

// TestSentenceSplitterChunkInvariant 验证分片粒度不影响结果：
// 同一段文本无论按什么粒度送入，切出的句子完全相同。LLM 的 token 边界不可控，
// 这条性质保证"。"被拆进两个 token、省略号被拆成两半时也不会串句。
func TestSentenceSplitterChunkInvariant(t *testing.T) {
	texts := []string{
		"你好，这是一段用来测试分句器的中文文本。它包含逗号、顿号以及感叹号！" +
			"最后以省略号结尾……还有一句收尾的话。",
		"The answer is 42. Next one is 3.14! Is that right? Visit example.com for more.",
		"他说：\"第一句。\"她答：\"第二句！\"然后两人都笑了。",
	}
	// 按每 n 个 rune 一片切分文本；n=0 表示整段一次送入。
	chunk := func(text string, n int) []string {
		if n == 0 {
			return []string{text}
		}
		runes := []rune(text)
		var out []string
		for i := 0; i < len(runes); i += n {
			out = append(out, string(runes[i:min(i+n, len(runes))]))
		}
		return out
	}

	// 顺手固定一份已知的切分结果，避免"所有粒度一致地切错"也能通过。
	want := []string{
		"你好，这是一段用来测试分句器的中文文本。",
		"它包含逗号、顿号以及感叹号！",
		"最后以省略号结尾……",
		"还有一句收尾的话。",
	}
	if got := feedAll(texts[0]); !reflect.DeepEqual(got, want) {
		t.Errorf("中文文本切分 = %q\nwant  %q", got, want)
	}

	for _, text := range texts {
		want := feedAll(chunk(text, 0)...)
		for _, n := range []int{1, 2, 3, 5, 8} {
			if got := feedAll(chunk(text, n)...); !reflect.DeepEqual(got, want) {
				t.Errorf("按 %d 个字符分片的结果与整体送入不同:\n整体 %q\n分片 %q", n, want, got)
			}
		}
	}
}

// TestSentenceSplitterReuse 验证 Flush 之后实例可以继续用于下一轮文本。
func TestSentenceSplitterReuse(t *testing.T) {
	s := NewSentenceSplitter()
	if got := s.Feed("这是第一轮的文本。"); got != nil {
		t.Fatalf("句号落在末尾应等 Flush，got = %q", got)
	}
	if got := s.Flush(); got != "这是第一轮的文本。" {
		t.Fatalf("Flush = %q, want 第一轮文本", got)
	}
	if got := s.Flush(); got != "" {
		t.Fatalf("缓冲区应已清空, got %q", got)
	}
	if got := s.Feed("这是第二轮的文本。第二句跟着。"); !reflect.DeepEqual(got, []string{"这是第二轮的文本。"}) {
		t.Fatalf("第二轮 got = %q, want 第一句已闭合", got)
	}
	if got := s.Flush(); got != "第二句跟着。" {
		t.Fatalf("Flush = %q, want 第二句", got)
	}
}

func TestSentenceSplitterEmptyInput(t *testing.T) {
	s := NewSentenceSplitter()
	if got := s.Feed(""); got != nil {
		t.Fatalf("空增量不应产出句子: %q", got)
	}
	if got := s.Feed("\n\n  "); got != nil {
		t.Fatalf("纯空白不应产出句子: %q", got)
	}
	if got := s.Flush(); got != "" {
		t.Fatalf("Flush = %q, want 空串", got)
	}
}
