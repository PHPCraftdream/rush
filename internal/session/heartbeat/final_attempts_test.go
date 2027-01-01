package heartbeat

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Break by removing current.finalAttempts++ in failFinalWrite.
func TestClosedOwnerRetriesAreBounded(t *testing.T) {
	for _, unavailable := range []string{"blocked", "unset"} {
		t.Run(unavailable, func(t *testing.T) {
			d := setup(t)
			if unavailable == "blocked" {
				blocked := filepath.Join(d, "not-a-directory")
				if err := os.WriteFile(blocked, []byte("file"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("RUSH_HEARTBEAT_DIR", blocked)
			} else {
				t.Setenv("RUSH_HEARTBEAT_DIR", "")
			}
			t.Cleanup(QuiesceForTest)

			closed := NewOwner("closed", nil, false)
			live := NewOwner("live", nil, false)
			closedContext := closed.Bind(WithContext(context.Background(), Context{RootSessionID: "closed"}))
			liveContext := live.Bind(WithContext(context.Background(), Context{RootSessionID: "live"}))
			RecordRequest(closedContext, "p", "m", nil)
			RecordRequest(liveContext, "p", "m", nil)
			closed.Shutdown(time.Second)
			for range 5 {
				FlushForTest()
			}

			registry.Lock()
			if registry.rows[ownerKey(closed, Context{RootSessionID: "closed"})] != nil {
				registry.Unlock()
				t.Fatal("closed row survived its bounded failed writes")
			}
			if registry.rows[ownerKey(live, Context{RootSessionID: "live"})] == nil {
				registry.Unlock()
				t.Fatal("live row was discarded with failed closed rows")
			}
			registry.Unlock()

			t.Setenv("RUSH_HEARTBEAT_DIR", d)
			FlushForTest()
			entries, err := ReadAll()
			if err != nil || len(entries) != 1 || entries[0].Session != "live" || entries[0].StoredState != "running" {
				t.Fatalf("live row was not published after recovery: %#v, %v", entries, err)
			}
		})
	}
}
