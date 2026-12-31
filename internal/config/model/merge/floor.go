package cfgmerge

import (
	"encoding/json"
	"log/slog"
	"maps"
	"slices"

	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	"github.com/qjebbs/go-jsons"
)

type floorDocument struct {
	Permissions *cfgmodel.Permissions `json:"permissions"`
	Options     struct {
		AllowPrivateNetworkFetch *bool          `json:"allow_private_network_fetch"`
		MaxConcurrentRequests    map[string]int `json:"max_concurrent_requests"`
	} `json:"options"`
}

// ApplyGlobalFloor keeps a project config from loosening what the global
// documents restrict; a project may only tighten permissions, and
// options.allow_private_network_fetch and options.max_concurrent_requests are
// global-only. projectDocs is by path.
func ApplyGlobalFloor(cfg *cfgmodel.Config, globalDocs [][]byte, projectDocs map[string][]byte) error {
	for path, doc := range projectDocs {
		var project floorDocument
		if json.Unmarshal(doc, &project) == nil {
			if project.Options.AllowPrivateNetworkFetch != nil {
				slog.Warn("options.allow_private_network_fetch is global-only; the project value is ignored", "path", path)
			}
			if project.Options.MaxConcurrentRequests != nil {
				slog.Warn("options.max_concurrent_requests is global-only; the project value is ignored", "path", path)
			}
		}
	}
	var global floorDocument
	docs := slices.DeleteFunc(slices.Clone(globalDocs), func(d []byte) bool { return len(d) == 0 })
	if len(docs) != 0 {
		data, err := jsons.Merge(docs)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &global); err != nil {
			return err
		}
	}
	if cfg.Options != nil {
		allow := global.Options.AllowPrivateNetworkFetch
		cfg.Options.AllowPrivateNetworkFetch = allow != nil && *allow
		// Keep global-only request limits independent from workspace overlays.
		cfg.Options.MaxConcurrentRequests = maps.Clone(global.Options.MaxConcurrentRequests)
	}
	floor := global.Permissions
	if floor == nil {
		return nil
	}
	var merged cfgmodel.Permissions
	if cfg.Permissions != nil {
		merged = *cfg.Permissions
	}
	restrict := floor.Run != nil && floor.Run.Restrict
	// allowed_tools is consulted before the run allowlist.
	if restrict || floor.AllowedTools != nil {
		merged.AllowedTools = floor.AllowedTools
	}
	if floor.Run != nil {
		var run cfgmodel.RunPermissions
		if merged.Run != nil {
			run = *merged.Run
		}
		if restrict {
			run.Restrict = true
			run.AllowTools = floor.Run.AllowTools
			run.AllowBash = floor.Run.AllowBash
		}
		if len(floor.Run.WritePaths) > 0 {
			run.WritePaths = floor.Run.WritePaths
		}
		for _, path := range floor.Run.WriteDenyPaths {
			if !slices.Contains(run.WriteDenyPaths, path) {
				run.WriteDenyPaths = append(run.WriteDenyPaths, path)
			}
		}
		merged.Run = &run
	}
	cfg.Permissions = &merged
	return nil
}
