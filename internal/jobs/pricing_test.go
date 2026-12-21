package jobs

import (
	"math"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// The current models, priced as the list prices state them (USD per million tokens).
var (
	priceFable52  = ModelPrice{Input: 8, Output: 40, CacheRead: 0.2, CacheWrite: 10}
	priceOpus56   = ModelPrice{Input: 4, Output: 20, CacheRead: 0.2, CacheWrite: 5}
	priceSonnet56 = ModelPrice{Input: 2, Output: 10, CacheRead: 0.1, CacheWrite: 2.5}
	priceHaiku55  = ModelPrice{Input: 0.1, Output: 0.5, CacheRead: 0.01, CacheWrite: 0.125}
)

func assertPrice(t *testing.T, model string, want ModelPrice) {
	t.Helper()
	var c Config
	if got, ok := c.PriceFor(model); !ok || got != want {
		t.Errorf("%s: price %+v (found %v), want %+v", model, got, ok, want)
	}
}

// A full model id is priced as is, with the context suffix and with a snapshot date.
func TestCurrentModelFullIDPrices(t *testing.T) {
	for id, want := range map[string]ModelPrice{
		"claude-fable-5-2":  priceFable52,
		"claude-opus-5-6":   priceOpus56,
		"claude-sonnet-5-6": priceSonnet56,
	} {
		for _, model := range []string{id, id + "[1m]", id + "-20261201", id + "-20261201[1m]"} {
			assertPrice(t, model, want)
		}
	}
}

// A CLI alias costs what the model it resolves to costs.
func TestAliasPricesCurrentModel(t *testing.T) {
	for alias, want := range map[string]ModelPrice{
		"fable": priceFable52, "opus": priceOpus56, "sonnet": priceSonnet56, "haiku": priceHaiku55,
	} {
		assertPrice(t, alias, want)
		assertPrice(t, alias+"[1m]", want)
	}
}

func TestSonnet55CacheReadPrice(t *testing.T) {
	assertPrice(t, "claude-sonnet-5-5", priceSonnet56)
}

// Rows of older models keep their prices.
func TestOlderModelPricesUnchanged(t *testing.T) {
	opus5 := ModelPrice{Input: 5, Output: 25, CacheRead: 0.5, CacheWrite: 6.25}
	opus4 := ModelPrice{Input: 15, Output: 75, CacheRead: 1.5, CacheWrite: 18.75}
	sonnet4 := ModelPrice{Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75}
	for model, want := range map[string]ModelPrice{
		"claude-fable-5-1":  {Input: 10, Output: 50, CacheRead: 0.25, CacheWrite: 12.5},
		"claude-fable-5":    {Input: 10, Output: 50, CacheRead: 1, CacheWrite: 12.5},
		"claude-opus-5-5":   priceOpus56,
		"claude-opus-5":     opus5,
		"claude-opus-4-8":   opus5,
		"claude-opus-4-7":   opus5,
		"claude-opus-4-6":   opus5,
		"claude-opus-4-5":   opus5,
		"claude-opus-4-1":   opus4,
		"claude-opus-4":     opus4,
		"claude-opus-4-0":   opus4,
		"claude-sonnet-5":   {Input: 2, Output: 10, CacheRead: 0.2, CacheWrite: 2.5},
		"claude-sonnet-4-6": sonnet4,
		"claude-sonnet-4-5": sonnet4,
		"claude-sonnet-4":   sonnet4,
		"claude-sonnet-4-0": sonnet4,
		"claude-haiku-5-5":  priceHaiku55,
		"claude-haiku-4-5":  {Input: 1, Output: 5, CacheRead: 0.1, CacheWrite: 1.25},
	} {
		assertPrice(t, model, want)
	}
}

// The current ids are treated like their predecessors everywhere a model name is looked at:
// validation, runner and family detection, the advisor check, statistics grouping and the cost
// estimate of a usage record.
func TestCurrentModelIDsHandledLikePredecessors(t *testing.T) {
	m := newManager(t)
	usage := TokenUsage{Input: 1e6, Output: 1e6, CacheRead: 1e6, CacheWrite: 1e6}
	for _, pair := range []struct {
		old, current string
		cost         float64 // of usage at the current model's price
	}{
		{"claude-fable-5-1", "claude-fable-5-2", 58.2},
		{"claude-opus-5-5", "claude-opus-5-6", 29.2},
		{"claude-sonnet-5-5", "claude-sonnet-5-6", 14.6},
	} {
		for _, model := range []string{pair.old, pair.current, pair.current + "[1m]"} {
			if err := ValidateModel(model); err != nil {
				t.Errorf("%s: %v", model, err)
			}
			if got, err := ResolveModel("fix", model, "hard"); err != nil || got != model {
				t.Errorf("%s: resolved to %q, %v", model, got, err)
			}
			runner, err := ResolveRunner("", model)
			if err != nil || runner != store.RunnerClaude {
				t.Errorf("%s: runner %q, %v", model, runner, err)
			}
			if f := ModelFamily(runner, model); f != "anthropic" {
				t.Errorf("%s: family %q", model, f)
			}
			crew, err := m.validateCrew(StartRequest{Kind: "fix", Crew: CrewRequest{AdvisorModel: model}}, store.RunnerClaude)
			if err != nil || crew == nil || crew.AdvisorModel != model {
				t.Errorf("%s as advisor: %+v, %v", model, crew, err)
			}
		}
		rep, err := Summarize([]*store.JobStats{{Model: pair.old}, {Model: pair.current}}, "model")
		if err != nil {
			t.Fatal(err)
		}
		keys := map[string]int{}
		for _, g := range rep.Groups {
			keys[g.Key] = g.Jobs
		}
		if len(keys) != 2 || keys[pair.old] != 1 || keys[pair.current] != 1 {
			t.Errorf("%s / %s: stats groups %v", pair.old, pair.current, keys)
		}
		if got, ok := m.estimateTokenCost(pair.current, usage, false); !ok || math.Abs(got-pair.cost) > 1e-9 {
			t.Errorf("%s: estimated cost %v (priced %v), want %v", pair.current, got, ok, pair.cost)
		}
	}
}
