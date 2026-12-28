package service

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/announcementimage"
	"golang.org/x/net/idna"
)

const (
	maxCustomHeaderButtons       = 20
	maxCustomHeaderButtonContent = 32 * 1024
)

var headerButtonIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// CustomHeaderButton is the public representation of an administrator-configured header action.
// Content contains the author's source and must be sanitized after HTML or Markdown rendering.
type CustomHeaderButton struct {
	ID            string `json:"id"`
	Text          string `json:"text"`
	Icon          string `json:"icon"`
	IconURL       string `json:"icon_url,omitempty"`
	Action        string `json:"action"`
	URL           string `json:"url"`
	Title         string `json:"title"`
	Content       string `json:"content"`
	ContentFormat string `json:"content_format"`
}

func parseCustomHeaderButtons(raw string) []CustomHeaderButton {
	var buttons []CustomHeaderButton
	if err := json.Unmarshal([]byte(raw), &buttons); err != nil {
		return []CustomHeaderButton{}
	}
	// Keep the built-in icon and other buttons usable if stored icon data is invalid.
	for i := range buttons {
		if _, ok := announcementimage.NameFromURL(buttons[i].IconURL); !ok {
			buttons[i].IconURL = ""
		}
	}
	normalized, err := normalizeCustomHeaderButtons(buttons)
	if err != nil {
		return []CustomHeaderButton{}
	}
	return normalized
}

func normalizeCustomHeaderButtons(buttons []CustomHeaderButton) ([]CustomHeaderButton, error) {
	if len(buttons) > maxCustomHeaderButtons {
		return nil, fmt.Errorf("at most %d custom header buttons are allowed", maxCustomHeaderButtons)
	}
	normalized := make([]CustomHeaderButton, 0, len(buttons))
	seen := make(map[string]struct{}, len(buttons))
	for i, button := range buttons {
		button, err := normalizeCustomHeaderButton(button)
		if err != nil {
			return nil, fmt.Errorf("custom header button %d: %w", i+1, err)
		}
		if _, exists := seen[button.ID]; exists {
			return nil, fmt.Errorf("custom header button %d: duplicate ID", i+1)
		}
		seen[button.ID] = struct{}{}
		normalized = append(normalized, button)
	}
	return normalized, nil
}

func normalizeCustomHeaderButton(button CustomHeaderButton) (CustomHeaderButton, error) {
	if !headerButtonIDPattern.MatchString(button.ID) {
		return button, fmt.Errorf("id must contain 1–64 letters (A–Z, a–z), digits, hyphens or underscores")
	}
	button.Text = strings.TrimSpace(button.Text)
	if button.Text == "" || utf8.RuneCountInString(button.Text) > 40 {
		return button, fmt.Errorf("text must contain 1–40 characters")
	}
	switch button.Icon {
	case "", "qq", "wechat", "telegram":
	default:
		return button, fmt.Errorf("icon must be empty, qq, wechat, or telegram")
	}
	if button.IconURL != "" {
		if _, ok := announcementimage.NameFromURL(button.IconURL); !ok {
			return button, fmt.Errorf("icon_url must be a site-relative uploaded image path")
		}
	}
	switch button.Action {
	case "link":
		button.URL = strings.TrimSpace(button.URL)
		if !validCustomHeaderButtonURL(button.URL) {
			return button, fmt.Errorf("url must be an HTTP(S) URL without credentials or a site-relative path, up to 2048 bytes")
		}
		button.Title = ""
		button.Content = ""
		if button.ContentFormat == "" {
			button.ContentFormat = "markdown"
		}
	case "dialog":
		button.URL = ""
		button.Title = strings.TrimSpace(button.Title)
		if button.Title == "" || utf8.RuneCountInString(button.Title) > 200 {
			return button, fmt.Errorf("title must contain 1–200 characters")
		}
		if strings.TrimSpace(button.Content) == "" || len(button.Content) > maxCustomHeaderButtonContent {
			return button, fmt.Errorf("content is required and must be at most %d bytes", maxCustomHeaderButtonContent)
		}
	default:
		return button, fmt.Errorf("action must be link or dialog")
	}
	if button.ContentFormat != "markdown" && button.ContentFormat != "html" {
		return button, fmt.Errorf("content_format must be markdown or html")
	}
	return button, nil
}

func (s *SettingService) validateCustomHeaderButtonIcons(buttons []CustomHeaderButton) error {
	var dataDir string
	if s.cfg != nil {
		dataDir = s.cfg.Pricing.DataDir
	}
	store := announcementimage.NewStore(dataDir)
	for i, button := range buttons {
		if button.IconURL == "" {
			continue
		}
		name, _ := announcementimage.NameFromURL(button.IconURL) // Already normalized.
		file, err := store.Open(name)
		if err != nil {
			return fmt.Errorf("custom header button %d: icon_url must refer to an uploaded image", i+1)
		}
		_ = file.Close()
	}
	return nil
}

func validCustomHeaderButtonURL(raw string) bool {
	if raw == "" || len(raw) > 2048 || strings.ContainsRune(raw, '\\') ||
		strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if strings.HasPrefix(raw, "/") {
		return !strings.HasPrefix(raw, "//") && !strings.HasPrefix(u.Path, "//") &&
			!strings.ContainsRune(u.Path, '\\') && utf8.ValidString(u.Path)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return false
		}
	}
	if strings.HasPrefix(u.Host, "[") {
		return net.ParseIP(u.Hostname()) != nil
	}
	_, err = idna.Lookup.ToASCII(u.Hostname())
	return err == nil
}
