package runner

import "github.com/zekihan/argus/internal/result"

type CatalogEntry struct {
	Check       string
	Timing      Timing
	Collections []result.Collection
}

// Catalog reports startup route and expected-item registrations.
func (r *Runner) Catalog() []CatalogEntry {
	catalog := make([]CatalogEntry, 0, len(r.entries))
	for _, e := range r.entries {
		catalog = append(catalog, CatalogEntry{e.check.Name(), e.timing, e.described})
	}
	return catalog
}
