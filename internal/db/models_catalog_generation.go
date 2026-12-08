package db

// KV scopes the /v1/models catalog reads. A write to any of them can change
// which models the gateway publishes.
const (
	disabledModelsScope = "disabledModels"
	modelAliasesScope   = "modelAliases"
)

// ModelsCatalogGeneration returns the generation of the data the /v1/models
// catalog is derived from. A reader that memoizes a catalog captures this
// before it derives one and refuses to serve the memo once the value moves.
func (r *Repo) ModelsCatalogGeneration() uint64 {
	if r == nil {
		return 0
	}
	return r.modelsCatalogGen.Load()
}

// InvalidateModelsCatalog retires every memoized /v1/models catalog derived
// from this repository. Every write that can change what the gateway
// publishes calls it: connections, combos, and the kv scopes the catalog reads
// (disabledModels, customModels, modelAliases).
//
// It is a counter rather than a callback so the invalidation crosses handler
// instances: the dashboard handler that writes a disabled-model row and the
// chat handler that serves /v1/models are different objects sharing one Repo.
func (r *Repo) InvalidateModelsCatalog() {
	if r == nil {
		return
	}
	r.modelsCatalogGen.Add(1)
}
