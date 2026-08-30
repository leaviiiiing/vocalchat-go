package tools

import (
	"context"
	"testing"
)

func TestCalculatorEval(t *testing.T) {
	c := calculator{}
	cases := []struct {
		expr    string
		want    string
		wantErr bool
	}{
		{" (12+34)*2 ", "92", false},
		{"10/4", "2.5", false},
		{"2*3+1", "7", false},
		{"-(3+4)", "-7", false},
		{"1/0", "", true},
		{"2++3", "", true},
	}
	for _, tc := range cases {
		got, err := c.Execute(context.Background(), map[string]any{"expression": tc.expr})
		if tc.wantErr {
			if err == nil {
				t.Errorf("expr %q: want error, got %q", tc.expr, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("expr %q: unexpected error %v", tc.expr, err)
			continue
		}
		if got != tc.want {
			t.Errorf("expr %q = %q, want %q", tc.expr, got, tc.want)
		}
	}
}

func TestGetTime(t *testing.T) {
	out, err := (getTime{}).Execute(context.Background(), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out) == 0 {
		t.Fatal("get_time 输出为空")
	}
}
