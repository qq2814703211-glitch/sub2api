package service

import (
	"regexp"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const maxAPIKeyModelAliases = 50

var (
	apiKeyAliasID         = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
	apiKeyOriginalModelID = regexp.MustCompile("^[A-Za-z0-9@][A-Za-z0-9._/:@+-]{0,255}$")
)

func normalizeAPIKeyModelAliases(input []domain.APIKeyModelAlias) ([]domain.APIKeyModelAlias, error) {
	if len(input) > maxAPIKeyModelAliases {
		return nil, infraerrors.BadRequest("INVALID_API_KEY_MODEL_ALIASES", "An API key can have up to 50 model aliases")
	}
	aliases := make([]domain.APIKeyModelAlias, 0, len(input))
	seen := make(map[string]bool, len(input))
	for _, entry := range input {
		entry.Alias = strings.TrimSpace(entry.Alias)
		entry.OriginalModel = strings.TrimSpace(entry.OriginalModel)
		alias := strings.ToLower(entry.Alias)
		if !apiKeyAliasID.MatchString(entry.Alias) || !apiKeyOriginalModelID.MatchString(entry.OriginalModel) || seen[alias] {
			return nil, infraerrors.BadRequest("INVALID_API_KEY_MODEL_ALIASES", "Each model alias must be unique and contain valid model IDs")
		}
		seen[alias] = true
		aliases = append(aliases, entry)
	}
	for _, entry := range aliases {
		if seen[strings.ToLower(entry.OriginalModel)] {
			return nil, infraerrors.BadRequest("INVALID_API_KEY_MODEL_ALIASES", "An original model ID cannot also be an alias on this API key")
		}
	}
	return aliases, nil
}

// ModelAliasTarget resolves an exact client-facing alias from this key only.
func (key *APIKey) ModelAliasTarget(alias string) (string, bool) {
	for _, entry := range key.ModelAliases {
		if entry.Alias == alias {
			return entry.OriginalModel, true
		}
	}
	return alias, false
}
