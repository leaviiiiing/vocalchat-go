// Package tools 内置工具集。AgentLoop 的白名单工具在这里注册，
// 后续新增工具只需实现 domain.Tool 并加入 Registry。
package tools

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
)

// Registry 返回 MVP 内置的全部工具。
func Registry() []domain.Tool {
	return []domain.Tool{
		calculator{},
		getTime{},
		echo{},
	}
}

// ---- calculator：安全表达式求值（递归下降，不依赖 eval） ----

type calculator struct{}

func (calculator) Name() string        { return "calculator" }
func (calculator) Description() string { return "计算数学表达式，支持加减乘除与括号，例如 (12+34)*2" }
func (calculator) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"expression": map[string]any{"type": "string", "description": "数学表达式"},
		},
		"required": []string{"expression"},
	}
}
func (calculator) Execute(_ context.Context, args map[string]any) (string, error) {
	expr, _ := args["expression"].(string)
	if strings.TrimSpace(expr) == "" {
		return "", errors.New("expression 不能为空")
	}
	v, err := evalExpr(expr)
	if err != nil {
		return "", fmt.Errorf("表达式求值失败: %w", err)
	}
	return strconv.FormatFloat(v, 'f', -1, 64), nil
}

// evalExpr 递归下降求值器：表达式 := 加减项，项 := 乘除因子，因子 := 数字 | (表达式) | -因子
func evalExpr(s string) (float64, error) {
	p := &parser{s: s}
	v, err := p.parseExpr()
	if err != nil {
		return 0, err
	}
	p.skipSpace()
	if p.pos != len(p.s) {
		return 0, fmt.Errorf("位置 %d 存在无法解析的字符 %q", p.pos, p.s[p.pos])
	}
	return v, nil
}

type parser struct {
	s   string
	pos int
}

func (p *parser) skipSpace() {
	for p.pos < len(p.s) && unicode.IsSpace(rune(p.s[p.pos])) {
		p.pos++
	}
}

func (p *parser) parseExpr() (float64, error) {
	v, err := p.parseTerm()
	if err != nil {
		return 0, err
	}
	for {
		p.skipSpace()
		if p.pos >= len(p.s) {
			return v, nil
		}
		switch p.s[p.pos] {
		case '+':
			p.pos++
			rhs, err := p.parseTerm()
			if err != nil {
				return 0, err
			}
			v += rhs
		case '-':
			p.pos++
			rhs, err := p.parseTerm()
			if err != nil {
				return 0, err
			}
			v -= rhs
		default:
			return v, nil
		}
	}
}

func (p *parser) parseTerm() (float64, error) {
	v, err := p.parseFactor()
	if err != nil {
		return 0, err
	}
	for {
		p.skipSpace()
		if p.pos >= len(p.s) {
			return v, nil
		}
		switch p.s[p.pos] {
		case '*':
			p.pos++
			rhs, err := p.parseFactor()
			if err != nil {
				return 0, err
			}
			v *= rhs
		case '/':
			p.pos++
			rhs, err := p.parseFactor()
			if err != nil {
				return 0, err
			}
			if rhs == 0 {
				return 0, errors.New("除数为 0")
			}
			v /= rhs
		default:
			return v, nil
		}
	}
}

func (p *parser) parseFactor() (float64, error) {
	p.skipSpace()
	if p.pos >= len(p.s) {
		return 0, errors.New("表达式意外结束")
	}
	if p.s[p.pos] == '(' {
		p.pos++
		v, err := p.parseExpr()
		if err != nil {
			return 0, err
		}
		p.skipSpace()
		if p.pos >= len(p.s) || p.s[p.pos] != ')' {
			return 0, errors.New("缺少右括号")
		}
		p.pos++
		return v, nil
	}
	if p.s[p.pos] == '-' {
		p.pos++
		v, err := p.parseFactor()
		if err != nil {
			return 0, err
		}
		return -v, nil
	}
	return p.parseNumber()
}

func (p *parser) parseNumber() (float64, error) {
	start := p.pos
	for p.pos < len(p.s) && (unicode.IsDigit(rune(p.s[p.pos])) || p.s[p.pos] == '.') {
		p.pos++
	}
	if start == p.pos {
		return 0, fmt.Errorf("位置 %d 期望数字", p.pos)
	}
	return strconv.ParseFloat(p.s[start:p.pos], 64)
}

// ---- getTime：当前时间 ----

type getTime struct{}

func (getTime) Name() string        { return "get_time" }
func (getTime) Description() string { return "获取当前日期时间（本地时间与 UTC）" }
func (getTime) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (getTime) Execute(_ context.Context, _ map[string]any) (string, error) {
	now := time.Now()
	return fmt.Sprintf("本地时间 %s / UTC %s", now.Format(time.RFC3339), now.UTC().Format(time.RFC3339)), nil
}

// ---- echo：占位工具，演示多工具注册 ----

type echo struct{}

func (echo) Name() string        { return "echo" }
func (echo) Description() string { return "原样返回文本，用于验证工具调用链路" }
func (echo) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text": map[string]any{"type": "string", "description": "要回显的文本"},
		},
		"required": []string{"text"},
	}
}
func (echo) Execute(_ context.Context, args map[string]any) (string, error) {
	text, _ := args["text"].(string)
	if text == "" {
		return "", errors.New("text 不能为空")
	}
	return text, nil
}
