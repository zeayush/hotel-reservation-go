// Package refund decides how much of a payment a cancellation returns (F17,
// IMPLEMENTATION_PLAN.md §6.3). A room type stores its policy as JSONB,
// {"name": …, "params": …}; the Registry turns that into a Policy.
//
// Money is integer paise, and percentages round down (domain.Percent).
package refund

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Input is what a policy decides on.
type Input struct {
	AmountPaise int64     // what the guest paid
	CheckinAt   time.Time // check-in date at the hotel's check-in time, in its timezone
	Now         time.Time
}

// Decision is a policy's answer.
type Decision struct {
	RefundPaise int64
}

// Policy decides a refund. A policy that forbids the cancellation returns
// domain.ErrCancellationNotAllowed. It is one of the interfaces declared by
// its implementations (§16.3): the policy is chosen per room type at run time.
type Policy interface {
	Name() string
	Evaluate(in Input) (Decision, error)
}

// Factory builds a policy from its params. A policy that wraps another (as
// no_after_checkin does) parses it with r.
type Factory func(params json.RawMessage, r *Registry) (Policy, error)

// Registry maps policy names to factories. Build it once in main with
// DefaultRegistry; it is read-only after that, so safe for concurrent use.
type Registry struct {
	factories map[string]Factory
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry { return &Registry{factories: map[string]Factory{}} }

// Register adds a policy. It panics on a duplicate name: a wiring bug.
func (r *Registry) Register(name string, f Factory) {
	if _, dup := r.factories[name]; dup {
		panic("refund: policy registered twice: " + name)
	}
	r.factories[name] = f
}

// DefaultRegistry has the four policies of §6.3: full, none, tiered and
// no_after_checkin.
func DefaultRegistry() *Registry {
	r := NewRegistry()
	r.Register("full", func(json.RawMessage, *Registry) (Policy, error) { return percent{name: "full", pct: 100}, nil })
	r.Register("none", func(json.RawMessage, *Registry) (Policy, error) { return percent{name: "none", pct: 0}, nil })
	r.Register("tiered", newTiered)
	r.Register("no_after_checkin", newNoAfterCheckin)
	return r
}

type spec struct {
	Name   string          `json:"name"`
	Params json.RawMessage `json:"params"`
}

// Parse builds the policy raw describes. A malformed spec, an unknown name or
// bad params is a *domain.ValidationError on refund_policy.
func (r *Registry) Parse(raw json.RawMessage) (Policy, error) {
	var s spec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, domain.Invalid("refund_policy", `must be an object like {"name":"full"}`)
	}
	f, ok := r.factories[s.Name]
	if !ok {
		return nil, domain.Invalid("refund_policy.name", "unknown policy %q", s.Name)
	}
	return f(s.Params, r)
}

// Validate reports whether raw is a policy Parse accepts. The catalog calls it
// when a room type is saved, so a bad policy is a 400 then, not a 500 at
// cancel time.
func (r *Registry) Validate(raw json.RawMessage) error {
	_, err := r.Parse(raw)
	return err
}

// percent refunds a fixed percentage: full (100) and none (0).
type percent struct {
	name string
	pct  int
}

func (p percent) Name() string { return p.name }

func (p percent) Evaluate(in Input) (Decision, error) {
	return Decision{RefundPaise: domain.Percent(in.AmountPaise, p.pct)}, nil
}

// Tier is one step of a tiered policy: cancelling at least MinHours before
// check-in refunds Percent.
type Tier struct {
	MinHours int `json:"min_hours"`
	Percent  int `json:"percent"`
}

// tiered refunds by how long before check-in the cancellation comes. Tiers
// are kept by MinHours, descending; the first one reached wins, and a
// cancellation that reaches none (after check-in, with no 0-hour tier)
// refunds nothing.
type tiered struct {
	tiers []Tier
}

func newTiered(params json.RawMessage, _ *Registry) (Policy, error) {
	var p struct {
		Tiers []Tier `json:"tiers"`
	}
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.DisallowUnknownFields()
	if len(params) == 0 || dec.Decode(&p) != nil || len(p.Tiers) == 0 {
		return nil, domain.Invalid("refund_policy.params", `tiered needs {"tiers":[{"min_hours":48,"percent":50}, …]}`)
	}
	seen := map[int]bool{}
	for _, t := range p.Tiers {
		switch {
		case t.MinHours < 0:
			return nil, domain.Invalid("refund_policy.params.tiers", "min_hours must not be negative")
		case t.Percent < 0 || t.Percent > 100:
			return nil, domain.Invalid("refund_policy.params.tiers", "percent must be 0..100, got %d", t.Percent)
		case seen[t.MinHours]:
			return nil, domain.Invalid("refund_policy.params.tiers", "min_hours %d appears twice", t.MinHours)
		}
		seen[t.MinHours] = true
	}
	tiers := append([]Tier(nil), p.Tiers...)
	sort.Slice(tiers, func(i, j int) bool { return tiers[i].MinHours > tiers[j].MinHours })
	return tiered{tiers: tiers}, nil
}

func (tiered) Name() string { return "tiered" }

func (p tiered) Evaluate(in Input) (Decision, error) {
	before := in.CheckinAt.Sub(in.Now)
	for _, t := range p.tiers {
		if before >= time.Duration(t.MinHours)*time.Hour {
			return Decision{RefundPaise: domain.Percent(in.AmountPaise, t.Percent)}, nil
		}
	}
	return Decision{}, nil
}

// noAfterCheckin forbids cancelling once the check-in time has passed, and
// otherwise defers to its inner policy.
type noAfterCheckin struct {
	inner Policy
}

func newNoAfterCheckin(params json.RawMessage, r *Registry) (Policy, error) {
	var p struct {
		Inner json.RawMessage `json:"inner"`
	}
	if len(params) > 0 {
		dec := json.NewDecoder(bytes.NewReader(params))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			return nil, domain.Invalid("refund_policy.params", `no_after_checkin takes {"inner":{"name":…}}`)
		}
	}
	if len(p.Inner) == 0 {
		p.Inner = json.RawMessage(`{"name":"full"}`)
	}
	inner, err := r.Parse(p.Inner)
	if err != nil {
		return nil, err
	}
	return noAfterCheckin{inner: inner}, nil
}

func (noAfterCheckin) Name() string { return "no_after_checkin" }

func (p noAfterCheckin) Evaluate(in Input) (Decision, error) {
	if !in.Now.Before(in.CheckinAt) {
		return Decision{}, fmt.Errorf("check-in was at %s: %w", in.CheckinAt.Format(time.RFC3339), domain.ErrCancellationNotAllowed)
	}
	return p.inner.Evaluate(in)
}
