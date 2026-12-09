package repository

import "testing"

// 识别 SSE 载荷帧必须跨读取边界：写入端的 TCP/压缩切分会把 "data:" 切成
// "da" + "ta:"。若状态机不跨读取保留，这类切分会漏判为「无载荷」，从而在客户端
// 断开后按空闲预算提前取消，丢掉尾部 usage（生产 2026-12-08 的 0/0/0 形态）。
func TestCancelOnCloseBodyObserveSSEPayload(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
		want   bool
	}{
		{"single data line", []string{"data: {\"a\":1}\n\n"}, true},
		{"split marker across reads", []string{"da", "ta: {\"a\":1}\n\n"}, true},
		{"only keepalive comments", []string{": ping\n\n", ": ping\n\n"}, false},
		{"keepalive then data", []string{": ping\n\n", "data: {\"a\":1}\n\n"}, true},
		{"event and id lines without data", []string{"event: message\nid: 1\n\n"}, false},
		{"data marker not at line start", []string{"xxdata: 1\n"}, false},
		{"retry field only", []string{"retry: 1000\n\n"}, false},
		{"data then split marker in same buffer", []string{"data: 1\nda", "ta: 2\n"}, true},
		{"comment line keeps lineStart state", []string{": ping\n", "data: 1\n"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := &cancelOnCloseBody{atLineStart: true}
			var got bool
			for _, chunk := range tc.chunks {
				if b.observeSSEPayload([]byte(chunk)) {
					got = true
				}
			}
			if got != tc.want {
				t.Fatalf("observeSSEPayload(%q) = %v, want %v", tc.chunks, got, tc.want)
			}
		})
	}
}
