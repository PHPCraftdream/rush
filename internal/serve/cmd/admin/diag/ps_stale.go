// `rush ps`: current-slot lookup and STALE-MODEL cause detection.
package diag

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"strings"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/io/docread"
	"github.com/PHPCraftdream/rush/internal/config/io/fsx/fileid"
	"github.com/PHPCraftdream/rush/internal/session/heartbeat"
)

// psSlotNames is the fixed display and JSON order of the four model slots.
var psSlotNames = []string{"smart", "fast", "worker", "reviewer"}

const psSettingsMaxBytes = 256 * 1024

// psSlotModel is one slot's currently selected provider/model pair.
type psSlotModel struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// psSlots holds the current slot selection; known=false means the settings
// file could not be read and slots are reported as unknown.
type psSlots struct {
	known  bool
	bySlot map[string]psSlotModel
}

var psSlotsFunc = readPsSlotsErr

func readPsSlots() psSlots {
	slots, _ := psSlotsFunc()
	return slots
}

func readPsSlotsErr() (psSlots, error) {
	legacy := docread.LegacySlotOf(config.GlobalConfigData())
	if err := docread.CheckBackupOnlySlot(legacy); err != nil {
		return psSlots{}, psSlotsReadReason(err)
	}
	selected := docread.SelectConfigSlot(legacy)
	f, err := fileid.OpenStableConfigFile(selected)
	if err != nil {
		return psSlots{}, psSlotsReadReason(err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return psSlots{}, psSlotsReadReason(err)
	} else if fi.Size() > psSettingsMaxBytes {
		return psSlots{}, errors.New("settings document exceeds size cap")
	}
	data, err := io.ReadAll(io.LimitReader(f, psSettingsMaxBytes+1))
	if err != nil {
		return psSlots{}, psSlotsReadReason(err)
	}
	if len(data) > psSettingsMaxBytes {
		return psSlots{}, errors.New("settings document exceeds size cap")
	}
	if docread.IsKtavConfigPath(selected) {
		if data, err = docread.DecodeConfigDocument(selected, data); err != nil {
			return psSlots{}, errors.New("settings decode failed")
		}
	}
	var doc struct {
		Models map[string]psSlotModel `json:"models"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return psSlots{}, errors.New("settings decode failed")
	}
	out := psSlots{known: true, bySlot: map[string]psSlotModel{}}
	for _, slot := range psSlotNames {
		if m, ok := doc.Models[slot]; ok && m.Model != "" {
			out.bySlot[slot] = m
		}
	}
	return out, nil
}

func psSlotsReadReason(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("settings file not found")
	}
	return errors.New("settings unreadable")
}

// Stale-model causes, in detection-precedence order.
const (
	psCauseSlotAtStart     = "slot@start"
	psCausePerCall         = "per-call"
	psCauseSessionOverride = "session-override"
)

// psStaleModel is one stale-model finding for a live row.
type psStaleModel struct {
	Model string `json:"model"`
	Cause string `json:"cause"`
	Slot  string `json:"slot,omitempty"`
}

// psStaleModels lists the live row's models that no current slot points to,
// most recently used first, each with the cause that explains it. Stopped
// and stale rows never flag, and unreadable slots disable detection.
func psStaleModels(e heartbeat.Entry, slots psSlots) []psStaleModel {
	if !slots.known || (e.State != "running" && e.State != "idle") {
		return nil
	}
	current := map[string]bool{}
	for _, m := range slots.bySlot {
		current[psModelKey(m.Provider, m.Model)] = true
	}
	idx := psBuildStartIndex(e.SlotsAtStart)
	var out []psStaleModel
	for _, key := range psModelKeysByRecency(e) {
		m := e.Models[key]
		mk := psModelKey(m.Provider, m.Model)
		if mk == "" || mk == psModelKey("", psOtherModelName) || current[mk] {
			continue
		}
		cause, slot := psStaleCause(idx, m.Provider, m.Model, m.Sources)
		// Each matching model repeats the slot name: keep it short.
		out = append(out, psStaleModel{Model: mk, Cause: cause, Slot: psText(slot)})
	}
	return out
}

// psStaleCause explains why a live process is using a model no slot points
// to: it was a slot when the process started (slot@start), it carries call
// sources (per-call, e.g. title/summary/keepalive), or the session picked
// it itself (session-override).
func psStaleCause(idx psStartIndex, provider, model string, sources []string) (cause, slot string) {
	if s := idx.slotFor(psModelKey(provider, model), strings.ToLower(model)); s != "" {
		return psCauseSlotAtStart, s
	}
	if len(sources) > 0 {
		return psCausePerCall, ""
	}
	return psCauseSessionOverride, ""
}

// psStartIndex maps each normalized start-time slot selection to the
// lexicographically first slot that holds it.
type psStartIndex map[string]string

// psBuildStartIndex folds slotsAtStart into one lookup, once per entry:
// empty values are dropped and shared selections resolve to the first slot.
func psBuildStartIndex(slotsAtStart map[string]string) psStartIndex {
	idx := make(psStartIndex, len(slotsAtStart))
	for slot, v := range slotsAtStart {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" {
			continue
		}
		if cur, ok := idx[v]; !ok || slot < cur {
			idx[v] = slot
		}
	}
	return idx
}

// slotFor returns the earliest slot (lexicographically) whose start-time
// selection matches either the full provider/model pair or the bare model,
// mirroring the previous sorted-key scan. An empty slot name may win and
// surface as "no slot", as before.
func (idx psStartIndex) slotFor(pair, bare string) string {
	best, found := "", false
	for _, v := range []string{pair, bare} {
		if v == "" {
			continue
		}
		if s, ok := idx[v]; ok && (!found || s < best) {
			best, found = s, true
		}
	}
	return best
}
