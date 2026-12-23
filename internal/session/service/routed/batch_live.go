package routed

import (
	"context"
	"maps"

	"github.com/PHPCraftdream/rush/internal/session/batch/sessionbatchread"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
)

// RouteLiveReader makes r's live reads take each tree session from its tree
// database. It changes and returns r.
func RouteLiveReader(r *sessionbatchread.BatchLiveReader, sessions any) *sessionbatchread.BatchLiveReader {
	tree := treesOf(sessions)
	if r == nil || tree == nil {
		return r
	}
	r.Split = func(ctx context.Context, owners []string) map[string]sessionbatchread.BatchLiveResult {
		unrouted := *r
		unrouted.Split = nil
		if tree.Unavailable() != nil {
			return unrouted.BatchLiveForSessions(ctx, owners)
		}
		out := make(map[string]sessionbatchread.BatchLiveResult, len(owners))
		var shared []string
		for _, owner := range owners {
			if owner == "" {
				continue
			}
			// The zero shared handles come back for a shared session.
			conns, release, err := tree.Route(ctx, owner, treestore.Conns{})
			if err != nil {
				out[owner] = sessionbatchread.BatchLiveResult{Err: err}
				continue
			}
			if conns.Write == nil {
				release()
				shared = append(shared, owner)
				continue
			}
			one := unrouted
			one.Source = db.New(conns.Read)
			if one.TxStarter != nil {
				one.TxStarter = conns.Write
			}
			maps.Copy(out, one.BatchLiveForSessions(ctx, []string{owner}))
			release()
		}
		if len(shared) > 0 {
			maps.Copy(out, unrouted.BatchLiveForSessions(ctx, shared))
		}
		return out
	}
	return r
}

// BatchQueries returns the Queries reading sessionID's batch rows: shared, or
// those of its tree. Call release once done.
func BatchQueries(ctx context.Context, sessions any, sessionID string, shared *db.Queries) (*db.Queries, func(), error) {
	tree := treesOf(sessions)
	if tree == nil || tree.Unavailable() != nil {
		return shared, func() {}, nil
	}
	conns, release, err := tree.Route(ctx, sessionID, treestore.Conns{})
	if err != nil {
		return nil, nil, err
	}
	if conns.Write == nil {
		return shared, release, nil
	}
	return db.New(conns.Read), release, nil
}
