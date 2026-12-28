package cfgmodel

import "fmt"

// StoreOptions selects the session store layout.
type StoreOptions struct {
	// Layout per_tree, the default, puts the data of each new session tree in its
	// own database; nothing is migrated. The first such tree shuts older builds out for good.
	Layout string `json:"layout,omitempty" jsonschema:"description=single keeps one store. per_tree (default) keeps the data of each new session tree in its own database under trees/ in the data directory; existing sessions stay in the shared store. Once the first tree holds data older rush builds can no longer open that data directory and this cannot be undone.,enum=single,enum=per_tree,default=per_tree"`
}

// EffectiveLayout is the layout in force: an unset option means per_tree.
func (o StoreOptions) EffectiveLayout() string {
	if o.Layout == "" {
		return "per_tree"
	}
	return o.Layout
}

// Validate rejects an unknown layout.
func (o StoreOptions) Validate() error {
	switch o.Layout {
	case "", "single", "per_tree":
		return nil
	}
	return fmt.Errorf("options.store.layout must be single or per_tree, got %q", o.Layout)
}
