//go:build unit

package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizeCustomHeaderButtonsLimits(t *testing.T) {
	button := CustomHeaderButton{
		ID:            strings.Repeat("a", 64),
		Text:          strings.Repeat("微", 40),
		Icon:          "qq",
		Action:        "dialog",
		Title:         strings.Repeat("微", 200),
		Content:       strings.Repeat("a", 32*1024),
		ContentFormat: "markdown",
	}
	normalized, err := normalizeCustomHeaderButtons([]CustomHeaderButton{button})
	require.NoError(t, err)
	require.Equal(t, []CustomHeaderButton{button}, normalized)

	tests := []struct {
		name   string
		change func(*CustomHeaderButton)
	}{
		{"id", func(b *CustomHeaderButton) { b.ID += "a" }},
		{"text missing", func(b *CustomHeaderButton) { b.Text = " \t" }},
		{"text long", func(b *CustomHeaderButton) { b.Text += "微" }},
		{"icon", func(b *CustomHeaderButton) { b.Icon = "custom" }},
		{"action", func(b *CustomHeaderButton) { b.Action = "popup" }},
		{"title missing", func(b *CustomHeaderButton) { b.Title = " " }},
		{"title long", func(b *CustomHeaderButton) { b.Title += "微" }},
		{"content missing", func(b *CustomHeaderButton) { b.Content = " \n" }},
		{"content long", func(b *CustomHeaderButton) { b.Content += "a" }},
		{"content_format", func(b *CustomHeaderButton) { b.ContentFormat = "plain" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			changed := button
			tt.change(&changed)
			_, err := normalizeCustomHeaderButtons([]CustomHeaderButton{changed})
			require.Error(t, err)
		})
	}

	_, err = normalizeCustomHeaderButtons([]CustomHeaderButton{button, button})
	require.ErrorContains(t, err, "duplicate ID")

	buttons := make([]CustomHeaderButton, 20)
	for i := range buttons {
		buttons[i] = button
		buttons[i].ID = fmt.Sprintf("button-%d", i)
	}
	_, err = normalizeCustomHeaderButtons(buttons)
	require.NoError(t, err)
	_, err = normalizeCustomHeaderButtons(append(buttons, button))
	require.ErrorContains(t, err, "at most 20")
}

func TestCustomHeaderButtonURL(t *testing.T) {
	for _, raw := range []string{
		"https://example.test:8443/docs?q=1#quickstart", "http://localhost:8080/", "https://[::1]/docs",
		"https://例子.test/文档", "HTTPS://example.test/", "/", "/docs?q=1#quickstart", "/docs?q=https://example.test", "/encoded%20space",
	} {
		require.True(t, validCustomHeaderButtonURL(raw), "%q", raw)
	}
	for _, raw := range []string{
		"", "docs", "#anchor", "ftp://example.test", "file:///docs", "javascript:void(0)", "data:text/plain,example",
		"https:example.test", "https:///example.test", "https://", "https://example.test:65536/", "https://example.test:/",
		"https://user@example.test", "https://example.test/a b", "//example.test", "/%2Fexample.test",
		`/\example.test`, "/%5Cexample.test", "/broken%", "/doc\tname", "/" + strings.Repeat("a", 2048),
	} {
		require.False(t, validCustomHeaderButtonURL(raw), "%q", raw)
	}
}
