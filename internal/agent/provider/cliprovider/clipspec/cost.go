package clipspec

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"charm.land/fantasy"
)

// claude's total_cost_usd is a running total: each result event of one process
// repeats it (never sum them), and since 2.1.277 a resumed session starts from
// what the session had already spent.
var costRestoredSince = [3]int{2, 1, 277}

// reportedCostKey keys ReportedCost in a finish part's ProviderMetadata.
const reportedCostKey = "cliprovider.cost"

// ReportedCost is what the CLI itself says about one turn's money.
type ReportedCost struct {
	USD        *float64 `json:"usd,omitempty"` // this turn only
	BudgetStop bool     `json:"budget_stop,omitempty"`
}

// Options implements fantasy.ProviderOptionsData.
func (*ReportedCost) Options() {}

// MarshalJSON implements json.Marshaler.
func (c *ReportedCost) MarshalJSON() ([]byte, error) {
	type wire ReportedCost
	return json.Marshal((*wire)(c))
}

// UnmarshalJSON implements json.Unmarshaler.
func (c *ReportedCost) UnmarshalJSON(data []byte) error {
	type wire ReportedCost
	return json.Unmarshal(data, (*wire)(c))
}

// ReportedCostUSD returns the turn cost a finish part carries.
func ReportedCostUSD(metadata fantasy.ProviderMetadata) (float64, bool) {
	c, ok := metadata[reportedCostKey].(*ReportedCost)
	if !ok || c.USD == nil {
		return 0, false
	}
	return *c.USD, true
}

// BudgetStopped reports that the CLI ended the run on its own spend cap.
func BudgetStopped(metadata fantasy.ProviderMetadata) bool {
	c, ok := metadata[reportedCostKey].(*ReportedCost)
	return ok && c.BudgetStop
}

type budgetStopFailsKey struct{}

// BudgetStopFails makes a spent CLI cap an error: a summary cut by it must not
// replace history.
func BudgetStopFails(ctx context.Context) context.Context {
	return context.WithValue(ctx, budgetStopFailsKey{}, true)
}

type failedCostKey struct{}

// WithFailedCost receives the metadata of a run that reported money but ends
// without a finish part.
func WithFailedCost(ctx context.Context, sink func(fantasy.ProviderMetadata)) context.Context {
	return context.WithValue(ctx, failedCostKey{}, sink)
}

// ReportFailed hands that run's cost to the sink; a no-op once Metadata has
// built the finish part.
func (r *RunUsage) ReportFailed(ctx context.Context) {
	sink, ok := ctx.Value(failedCostKey{}).(func(fantasy.ProviderMetadata))
	if ok && !r.finished && r.cost.turn(r.ResumedCost) != nil {
		sink(r.Metadata())
	}
}

// runCost collects claude's cost figures from one run's output lines.
type runCost struct {
	total      float64 // latest running total
	version    string
	budgetStop bool
}

func (c *runCost) observe(line []byte) {
	if !bytes.Contains(line, []byte(`"total_cost_usd"`)) &&
		!bytes.Contains(line, []byte(`"claude_code_version"`)) &&
		!bytes.Contains(line, []byte(`"error_max_budget_usd"`)) {
		return
	}
	var ev struct {
		Type    string  `json:"type"`
		Subtype string  `json:"subtype"`
		Total   float64 `json:"total_cost_usd"`
		Version string  `json:"claude_code_version"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	switch {
	case ev.Type == "system" && ev.Version != "":
		c.version = ev.Version
	case ev.Type == "result":
		c.total = max(c.total, ev.Total) // a crash result may be zeroed
		c.budgetStop = c.budgetStop || ev.Subtype == "error_max_budget_usd"
	}
}

// restores reports whether this CLI carries a resumed session's spend over; an
// unknown version is taken as current.
func (c *runCost) restores() bool {
	parts := strings.SplitN(c.version, ".", 3)
	if len(parts) != 3 {
		return true
	}
	for i, p := range parts {
		p, _, _ = strings.Cut(p, "-")
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return true
		}
		if n != costRestoredSince[i] {
			return n > costRestoredSince[i]
		}
	}
	return true
}

// turn is this run's own cost; resumed is what its session had spent before.
// A total below that was not restored, so it is the run's own.
func (c *runCost) turn(resumed float64) *float64 {
	if c.total <= 0 {
		return nil
	}
	usd := c.total
	if c.restores() && usd >= resumed {
		usd -= resumed
	}
	return &usd
}

// SessionCost is what the CLI session will restore on the next resume. A
// killed process saved nothing, so it keeps the earlier figure.
func (r *RunUsage) SessionCost(killed bool) float64 {
	if killed || r.cost.total <= 0 {
		return r.ResumedCost
	}
	return r.cost.total
}

// BudgetStop reports that claude ended this run on the cap rush gave it, and
// the turn is to finish so rush's own max-cost rule judges it.
func (r *RunUsage) BudgetStop(t *TurnGuard) bool {
	return r.cost.budgetStop && t != nil && t.claude && t.guard.BudgetUSD > 0 && !t.budgetFails
}
