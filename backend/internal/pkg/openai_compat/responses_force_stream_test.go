package openai_compat

import "testing"

// ResponsesForceStreamEnabled 是「非流式 Responses 强制上游流式」的唯一判据：
// 后台写脏值时必须退回存量行为，不能意外改写上游协议。
func TestResponsesForceStreamEnabled(t *testing.T) {
	tests := []struct {
		name  string
		extra map[string]any
		want  bool
	}{
		{"nil extra", nil, false},
		{"empty extra", map[string]any{}, false},
		{"bool true", map[string]any{ExtraKeyResponsesForceStream: true}, true},
		{"bool false", map[string]any{ExtraKeyResponsesForceStream: false}, false},
		{"string true", map[string]any{ExtraKeyResponsesForceStream: "true"}, false},
		{"string 1", map[string]any{ExtraKeyResponsesForceStream: "1"}, false},
		{"number 1", map[string]any{ExtraKeyResponsesForceStream: 1}, false},
		{"number 0", map[string]any{ExtraKeyResponsesForceStream: 0}, false},
		{"nil value", map[string]any{ExtraKeyResponsesForceStream: nil}, false},
		{"empty object", map[string]any{ExtraKeyResponsesForceStream: map[string]any{}}, false},
		{"empty array", map[string]any{ExtraKeyResponsesForceStream: []any{}}, false},
		// 同键位以外的其它 extra 键不得影响判定。
		{"unrelated keys only", map[string]any{"openai_passthrough": true}, false},
		{"unrelated plus true", map[string]any{"openai_passthrough": true, ExtraKeyResponsesForceStream: true}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResponsesForceStreamEnabled(tt.extra); got != tt.want {
				t.Fatalf("ResponsesForceStreamEnabled(%v) = %v, want %v", tt.extra, got, tt.want)
			}
		})
	}
}

// 键名是对外契约（后台按字符串写入 accounts.extra），改动会让已配置的账号静默失效。
func TestResponsesForceStreamExtraKeyLiteral(t *testing.T) {
	if ExtraKeyResponsesForceStream != "openai_responses_force_stream" {
		t.Fatalf("extra key literal changed: %q", ExtraKeyResponsesForceStream)
	}
}
