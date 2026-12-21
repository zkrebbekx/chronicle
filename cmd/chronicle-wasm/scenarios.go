//go:build js && wasm

package main

import (
	"context"
	"time"
)

// A scenario scripts a short, deterministic story onto a fresh log so a
// visitor can read the bitemporal picture straight away. Each step sets the
// transaction clock explicitly before its write, which is what places a
// correction at a later transaction instant than the belief it revises.
type scenario struct {
	Name   string
	Title  string
	Blurb  string
	Kind   string
	Entity string
	Path   string // a field worth watching in the field-history panel
	Note   string // one line shown after loading, explaining what to look for

	FocusValid time.Time // where to drop the as-of crosshair on the valid axis
	FocusTx    time.Time // zero means "now" (the top of the grid)

	steps []step
}

// A step is one write in a scenario, made at transaction instant At.
type step struct {
	At         time.Time
	Correction bool // a correction rather than an assertion
	Data       string
	ValidFrom  time.Time
	ValidTo    time.Time
	Actor      string
	Reason     string
}

// run makes the scenario's writes in order. The caller holds e.mu.
func (sc *scenario) run(ctx context.Context, e *engine) error {
	for i := range sc.steps {
		st := &sc.steps[i]
		e.clock.Set(st.At)
		write := e.put
		if st.Correction {
			write = e.correct
		}
		_, err := write(ctx, sc.Kind, sc.Entity, []byte(st.Data), st.ValidFrom, st.ValidTo, st.Actor, st.Reason)
		if err != nil {
			return err
		}
	}
	return nil
}

func day(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// The people who write in more than one scenario step.
const (
	actorHR      = "Dana (HR)"
	actorPayroll = "Reyes (Payroll)"
)

// The scenario names, which the page passes to loadScenario.
const (
	scenarioSalary  = "salary"
	scenarioAddress = "address"
	scenarioBonus   = "bonus"
)

// scenarios returns every scenario in presentation order, flagship first.
func scenarios() []*scenario {
	return []*scenario{
		{
			Name:       scenarioSalary,
			Title:      "Retroactive salary correction",
			Blurb:      "A raise recorded on time, then an old figure corrected months later. The flagship: two beliefs about March coexist.",
			Kind:       "employee",
			Entity:     "alice",
			Path:       "/salary",
			Note:       "The left column (Mar–Jun) is split in transaction time: 100 was believed until July, then corrected to 110. The right column (Jun onward) is the real raise to 120. Drag the transaction slider down to watch the July correction disappear.",
			FocusValid: day(2024, time.April, 1),
			steps: []step{
				// March: HR records Alice's salary, effective March 1.
				{
					At: day(2024, time.March, 15), Data: `{"salary":100}`,
					ValidFrom: day(2024, time.March, 1),
					Actor:     actorHR, Reason: "Initial salary on record",
				},
				// June: a genuine merit raise, effective June 1. Splits the timeline.
				{
					At: day(2024, time.June, 10), Data: `{"salary":120}`,
					ValidFrom: day(2024, time.June, 1),
					Actor:     actorHR, Reason: "Merit raise effective June 1",
				},
				// July: we discover March–May was mis-entered — it was 110, not 100.
				{
					At: day(2024, time.July, 5), Correction: true, Data: `{"salary":110}`,
					ValidFrom: day(2024, time.March, 1), ValidTo: day(2024, time.June, 1),
					Actor: actorPayroll, Reason: "Mar-May was 110, not 100 (data-entry error)",
				},
			},
		},
		{
			Name:       scenarioAddress,
			Title:      "A late-learned move",
			Blurb:      "No correction — just a fact that became true later. Two adjacent valid-time boxes, one belief band.",
			Kind:       "person",
			Entity:     "bob",
			Path:       "/city",
			Note:       "Bob's address splits on the valid axis at September, not the transaction axis: both boxes are current belief. This is an ordinary change over time, distinct from a retroactive correction.",
			FocusValid: day(2024, time.October, 1),
			steps: []step{
				{
					At: day(2024, time.February, 1), Data: `{"city":"Denver","state":"CO"}`,
					ValidFrom: day(2020, time.January, 1),
					Actor:     "Sam (Records)", Reason: "Address on file",
				},
				{
					At: day(2024, time.September, 15), Data: `{"city":"Austin","state":"TX"}`,
					ValidFrom: day(2024, time.September, 1),
					Actor:     "Sam (Records)", Reason: "Moved to Austin, effective September 1",
				},
			},
		},
		{
			Name:       scenarioBonus,
			Title:      "A field that was recorded in error",
			Blurb:      "A bonus asserted, then dropped by a correction. The field-history panel shows absent to 10 to absent.",
			Kind:       "employee",
			Entity:     "carol",
			Path:       "/bonus",
			Note:       "Pick /bonus in the field-history panel: it appears (absent to 10) as an assertion, then disappears (10 to absent) as a correction. An absent field is not the same as a field set to null, and chronicle keeps them distinct.",
			FocusValid: day(2024, time.June, 1),
			steps: []step{
				{
					At: day(2024, time.April, 1), Data: `{"salary":90,"bonus":10}`,
					ValidFrom: day(2024, time.January, 1),
					Actor:     actorHR, Reason: "Compensation on record",
				},
				{
					At: day(2024, time.May, 1), Correction: true, Data: `{"salary":90}`,
					ValidFrom: day(2024, time.January, 1),
					Actor:     actorPayroll, Reason: "Bonus was recorded in error; removed",
				},
			},
		},
	}
}

// findScenario returns the named scenario, or nil.
func findScenario(name string) *scenario {
	for _, sc := range scenarios() {
		if sc.Name == name {
			return sc
		}
	}
	return nil
}

func scenarioList() []map[string]any {
	all := scenarios()
	out := make([]map[string]any, 0, len(all))
	for _, sc := range all {
		out = append(out, map[string]any{
			"name":   sc.Name,
			"title":  sc.Title,
			"blurb":  sc.Blurb,
			"kind":   sc.Kind,
			"entity": sc.Entity,
			keyPath:  sc.Path,
		})
	}
	return out
}
