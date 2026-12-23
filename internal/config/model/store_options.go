package cfgmodel

import "fmt"

// StoreOptions selects the session store layout.
type StoreOptions struct {
	// Layout per_tree puts the data of each new session tree in its own database;
	// nothing is migrated. The first such tree shuts older builds out for good.
	Layout string `json:"layout,omitempty" jsonschema:"description=single (default) keeps one store. per_tree keeps the data of each new session tree in its own database under trees/ in the data directory; existing sessions stay in the shared store. Once the first tree holds data older rush builds can no longer open that data directory and this cannot be undone.,enum=single,enum=per_tree,default=single"`
}

// Validate rejects an unknown layout. Empty means single.
func (o StoreOptions) Validate() error {
	switch o.Layout {
	case "", "single", "per_tree":
		return nil
	}
	return fmt.Errorf("options.store.layout must be single or per_tree, got %q", o.Layout)
}
