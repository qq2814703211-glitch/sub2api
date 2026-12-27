package service

// cloneWithheldCatalogRowsLocked returns a private copy of the manifest of
// withdrawn SKUs. Callers take it under PricingService.mu.RLock together with
// pricingData/pricingFold/catalogRevision so a request snapshot can never mix
// two published revisions: either the whole withdrawn set is present, or the
// snapshot was pinned before those SKUs were withdrawn or after they were
// restored. Later publishes assign a fresh map, so the copy is immutable.
func cloneWithheldCatalogRowsLocked(src map[string]bool) map[string]bool {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]bool, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}
