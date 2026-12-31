package domain

// APIKeyModelAlias maps a client-facing model ID to the model requested from the group.
type APIKeyModelAlias struct {
	OriginalModel string `json:"original_model"`
	Alias         string `json:"alias"`
}
