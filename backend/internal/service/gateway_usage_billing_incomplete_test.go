//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestClaudeUsageIncompleteForBackfill 锁定 Anthropic 口径的缺口判定：
// 零 token，或 output>0 而 input=0，且没有媒体/按次/缓存存储用量。
func TestClaudeUsageIncompleteForBackfill(t *testing.T) {
	for _, tt := range []struct {
		name string
		in   *ForwardResult
		want bool
	}{
		{
			name: "output>0 且 input=0 → 缺 input，标 incomplete",
			in:   &ForwardResult{Usage: ClaudeUsage{OutputTokens: 10}},
			want: true,
		},
		{
			name: "零 token → 标 incomplete",
			in:   &ForwardResult{},
			want: true,
		},
		{
			name: "input 与 output 都在 → 正常行",
			in:   &ForwardResult{Usage: ClaudeUsage{InputTokens: 120, OutputTokens: 10}},
			want: false,
		},
		{
			name: "只有 cache_read → 有真实 token，不标",
			in:   &ForwardResult{Usage: ClaudeUsage{CacheReadInputTokens: 4096}},
			want: false,
		},
		{
			name: "带生图用量 → 按媒体计费，不标",
			in:   &ForwardResult{Usage: ClaudeUsage{OutputTokens: 10}, ImageCount: 1},
			want: false,
		},
		{
			name: "带缓存存储时长 → 不标",
			in:   &ForwardResult{Usage: ClaudeUsage{OutputTokens: 10}, CacheStorageTokenHours: 3},
			want: false,
		},
		{
			name: "nil result → 不标",
			in:   nil,
			want: false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, claudeUsageIncompleteForBackfill(tt.in))
		})
	}
}
