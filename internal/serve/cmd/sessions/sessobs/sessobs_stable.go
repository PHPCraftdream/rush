package sessobs

// A one-shot read of a store that leaves no files behind. An ordinary mode=ro
// open of a cleanly closed WAL database creates -wal and -shm; immutable=1
// does not, but ignores the WAL and takes no locks, so it is used only when
// there is no pending WAL and its result stands only if the store kept still.

import (
	"context"
	"fmt"
	"os"

	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
)

const stableAttempts = 3

// storeStamp is the on-disk state that decides how a store may be read.
type storeStamp struct {
	wal     bool // the header says WAL mode
	size    int64
	mtime   int64
	walSize int64 // -1: no -wal
	shm     bool
}

// immutableOnly reports that mode=ro would create a sidecar while the main
// file alone holds all the data.
func (s storeStamp) immutableOnly() bool {
	return s.wal && (s.walSize < 0 || (s.walSize == 0 && !s.shm))
}

func stampOf(dbPath string) storeStamp {
	stamp := storeStamp{walSize: -1}
	if file, err := os.Open(dbPath); err == nil {
		// Bytes 18 and 19 are the write and read format versions; 2 is WAL.
		var versions [2]byte
		if _, err := file.ReadAt(versions[:], 18); err == nil {
			stamp.wal = versions[1] == 2
		}
		if info, err := file.Stat(); err == nil {
			stamp.size, stamp.mtime = info.Size(), info.ModTime().UnixNano()
		}
		_ = file.Close()
	}
	if info, err := os.Stat(dbPath + "-wal"); err == nil {
		stamp.walSize = info.Size()
	}
	_, err := os.Stat(dbPath + "-shm")
	stamp.shm = err == nil
	return stamp
}

// ReadStable calls read with immutable set when an ordinary read-only open
// would create sidecar files, and again if the store changed meanwhile. read
// must therefore publish nothing before ReadStable returns.
func ReadStable(dbPath string, read func(immutable bool) error) error {
	for range stableAttempts {
		before := stampOf(dbPath)
		immutable := before.immutableOnly()
		err := read(immutable)
		if !immutable || stampOf(dbPath) == before {
			return err
		}
	}
	return fmt.Errorf("%s kept changing while being read; run the command again", dbPath)
}

// Read is Open for a one-shot read of the selected store: the observer lives
// only inside read, which may run more than once (see ReadStable). Tree
// databases are still opened with mode=ro.
func Read(ctx context.Context, dataDir string, read func(*Observer) error) error {
	return ReadStable(storepath.ActivePath(dataDir), func(immutable bool) error {
		openDB := OpenRO
		if immutable {
			openDB = OpenImmutable
		}
		obs, err := open(ctx, dataDir, openDB)
		if err != nil {
			return err
		}
		defer obs.Close()
		return read(obs)
	})
}
