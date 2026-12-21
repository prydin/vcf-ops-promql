// Package storage lets the PromQL engine read from VCF Operations.
package storage

import (
	"fmt"
	"math"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prydin/ops-query/internal/ops"
)

// Labels on every series.
const (
	labelResourceID   = "resource_id"
	labelResourceName = "name"
	labelAdapterKind  = "adapter_kind"
	labelResourceKind = "resource_kind"
	labelState        = "state"
)

const stateStarted = "started"

// states maps the state label to the Ops resource state.
var states = map[string]string{
	"stopped":           "STOPPED",
	"starting":          "STARTING",
	stateStarted:        "STARTED",
	"stopping":          "STOPPING",
	"updating":          "UPDATING",
	"failed":            "FAILED",
	"maintained":        "MAINTAINED",
	"maintained_manual": "MAINTAINED_MANUAL",
	"removing":          "REMOVING",
	"deleted":           "NOT_EXISTING",
	"none":              "NONE",
	"unknown":           "UNKNOWN",
}

// reserved are labels planned for later. Treating them as property names would
// quietly return nothing.
var reserved = []string{"health", "status", "instance"}

// plan is a compiled selector. Query narrows the candidates in Ops, and every
// matcher is then checked again on what comes back, because Ops ignores case.
type plan struct {
	StatKey string
	Query   ops.ResourceQuery
	// Resource and Property are the matchers to check locally.
	Resource []*labels.Matcher
	Property []*labels.Matcher
	// Nothing means that the matchers contradict each other.
	Nothing bool
	// Unstarted means that the selector asks for resources that are not started.
	Unstarted bool
}

func compile(ms []*labels.Matcher) (*plan, error) {
	p := &plan{}
	var names, stateMs []*labels.Matcher
	for _, m := range ms {
		switch m.Name {
		case labels.MetricName:
			if m.Type != labels.MatchEqual || m.Value == "" {
				return nil, fmt.Errorf("unsupported matcher %s: the metric name must be given with =", m)
			}
			if p.StatKey != "" && p.StatKey != m.Value {
				p.Nothing = true
			}
			p.StatKey = m.Value
			continue
		case labelResourceKind:
			p.Query.ResourceKind = p.narrow(p.Query.ResourceKind, m)
		case labelAdapterKind:
			p.Query.AdapterKind = p.narrow(p.Query.AdapterKind, m)
		case labelResourceID:
			p.Query.ResourceID = p.narrow(p.Query.ResourceID, m)
		case labelResourceName:
			names = append(names, m)
		case labelState:
			stateMs = append(stateMs, m)
		default:
			if slices.Contains(reserved, m.Name) || strings.HasPrefix(m.Name, "tag:") || strings.HasPrefix(m.Name, "__") {
				return nil, fmt.Errorf("unsupported matcher %s: the label %s is not available yet", m, m.Name)
			}
			if m.Type != labels.MatchEqual {
				return nil, fmt.Errorf("unsupported matcher %s: properties can only be matched with = for now", m)
			}
			p.Property = append(p.Property, m)
			continue
		}
		p.Resource = append(p.Resource, m)
	}
	if p.StatKey == "" {
		return nil, fmt.Errorf("the selector needs a metric name, e.g. {\"cpu|usage_average\"}")
	}
	// Ops answers a malformed id with an error, but to PromQL it just does not match.
	if ids := p.Query.ResourceID; len(ids) > 0 {
		p.Query.ResourceID = slices.DeleteFunc(ids, func(id string) bool { return !uuid.MatchString(id) })
		p.Nothing = p.Nothing || len(p.Query.ResourceID) == 0
	}
	p.compileState(stateMs)
	if re := nameRegex(names); re != "" {
		p.Query.Regex = []string{re}
	}
	p.compileProperties()
	return p, nil
}

var uuid = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// narrow adds the values that m allows to an ORed Ops array. Matchers without a
// finite list of values are left to the local check.
func (p *plan) narrow(cur []string, m *labels.Matcher) []string {
	var vals []string
	switch m.Type {
	case labels.MatchEqual:
		vals = []string{m.Value}
	case labels.MatchRegexp:
		vals = slices.Clone(m.SetMatches())
	}
	if len(vals) == 0 {
		return cur
	}
	if cur != nil {
		vals = slices.DeleteFunc(vals, func(v string) bool { return !slices.Contains(cur, v) })
	}
	vals = slices.DeleteFunc(vals, func(v string) bool { return v == "" })
	if len(vals) == 0 {
		// Every resource has a kind, an adapter kind and an id.
		p.Nothing = true
		return cur
	}
	return vals
}

// compileState always sets the state. Ops hides resources that are not started
// as soon as a property condition is added, so the scope must be explicit.
func (p *plan) compileState(ms []*labels.Matcher) {
	if len(ms) == 0 {
		p.Query.ResourceState = []string{states[stateStarted]}
		return
	}
	for label, state := range states {
		if matchAll(ms, func(string) string { return label }) {
			p.Query.ResourceState = append(p.Query.ResourceState, state)
			p.Unstarted = p.Unstarted || label != stateStarted
		}
	}
	slices.Sort(p.Query.ResourceState)
	if len(p.Query.ResourceState) == 0 {
		p.Nothing = true
	}
}

// compileProperties pushes down what one flat AND or OR group can express.
func (p *plan) compileProperties() {
	eq := func(m *labels.Matcher) ops.Condition {
		return ops.Condition{Key: m.Name, Operator: "EQ", StringValue: &m.Value}
	}
	var text []ops.Condition
	var number *ops.Conditions
	for _, m := range p.Property {
		if m.Value == "" {
			continue // also matches a missing property
		}
		f, err := strconv.ParseFloat(m.Value, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			text = append(text, eq(m))
			continue
		}
		// The property may hold text or a number, and Ops compares by type.
		number = &ops.Conditions{Conjunction: "OR", Conditions: []ops.Condition{
			eq(m), {Key: m.Name, Operator: "EQ", DoubleValue: &f},
		}}
	}
	switch {
	case len(text) > 0:
		p.Query.PropertyConditions = &ops.Conditions{Conjunction: "AND", Conditions: text}
	case number != nil:
		p.Query.PropertyConditions = number
	}
}

// nameRegex puts all name matchers in one regex, since Ops reads only one. Ops
// uses Java syntax and matches the full name.
func nameRegex(ms []*labels.Matcher) string {
	var pos, neg []string
	for _, m := range ms {
		var re string
		switch m.Type {
		case labels.MatchEqual, labels.MatchNotEqual:
			re = regexp.QuoteMeta(m.Value)
		default:
			var ok bool
			if re, ok = javaRegex(m.Value); !ok {
				continue
			}
		}
		if m.Type == labels.MatchEqual || m.Type == labels.MatchRegexp {
			pos = append(pos, re)
		} else {
			neg = append(neg, re)
		}
	}
	if len(pos)+len(neg) == 0 {
		return ""
	}
	if len(pos) == 1 && len(neg) == 0 {
		return pos[0]
	}
	var b strings.Builder
	for _, re := range pos {
		fmt.Fprintf(&b, "(?=(?:%s)$)", re)
	}
	for _, re := range neg {
		fmt.Fprintf(&b, "(?!(?:%s)$)", re)
	}
	return b.String() + ".*"
}

// javaRegex rewrites a PromQL regex so that Java reads it the same way, or
// reports that it cannot. Go's parser expands classes such as [[:alpha:]] that
// Java would accept with another meaning.
func javaRegex(s string) (string, bool) {
	re, err := syntax.Parse(s, syntax.Perl|syntax.DotNL)
	if err != nil || !portable(re) {
		return "", false
	}
	return re.String(), true
}

func portable(re *syntax.Regexp) bool {
	re.Name = "" // Java writes named groups differently
	if re.Flags&syntax.FoldCase != 0 {
		for _, r := range re.Rune {
			if r > 127 {
				return false // Java folds only ASCII
			}
		}
	}
	for _, s := range re.Sub {
		if !portable(s) {
			return false
		}
	}
	return true
}

func matchAll(ms []*labels.Matcher, value func(name string) string) bool {
	for _, m := range ms {
		if !m.Matches(value(m.Name)) {
			return false
		}
	}
	return true
}
