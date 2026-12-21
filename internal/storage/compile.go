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

// Labels that are not properties. The first five are on every series.
const (
	labelResourceID   = "resource_id"
	labelResourceName = "name"
	labelAdapterKind  = "adapter_kind"
	labelResourceKind = "resource_kind"
	labelState        = "state"
	labelHealth       = "health"   // only when the query mentions it
	labelInstance     = "instance" // only on series of a stat key with instances
)

const stateStarted = "started"

// states maps the state label to the Ops resource state. NONE is left out: Ops
// returns no resources for it and rejects it next to other states. UNKNOWN on
// its own returns every resource, so it relies on the local check.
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
	"unknown":           "UNKNOWN",
}

var healths = []string{"GREEN", "YELLOW", "ORANGE", "RED", "GREY"}

// ownLabels never come from properties.
var ownLabels = []string{labels.MetricName, labelResourceID, labelResourceName, labelAdapterKind, labelResourceKind, labelState, labelHealth, labelInstance}

// unavailable are labels planned for later. Treating them as property names
// would quietly return nothing.
func unavailable(name string) bool {
	return name == "status" || strings.HasPrefix(name, "__")
}

// isProperty is also true for tags, which come from a property.
func isProperty(name string) bool { return !slices.Contains(ownLabels, name) && !unavailable(name) }

// plan is a compiled selector. Query narrows the candidates in Ops, and every
// matcher is then checked again on what comes back, because Ops ignores case.
type plan struct {
	// StatKey is set if the metric name is given with =.
	StatKey string
	Query   ops.ResourceQuery
	// The matchers to check locally, by what is needed to check them.
	Name     []*labels.Matcher
	Instance []*labels.Matcher
	Resource []*labels.Matcher
	Property []*labels.Matcher
	// Relations select by the name of a related resource. Ops checks them.
	Relations []relation
	// Nothing means that the matchers contradict each other.
	Nothing bool
	// Narrow means that a matcher says what kind of resource or which one.
	Narrow bool
	// Unstarted means that the selector asks for resources that are not started.
	Unstarted bool
}

func compile(ms []*labels.Matcher) (*plan, error) {
	p := &plan{}
	var names, stateMs, healthMs []*labels.Matcher
	for _, m := range ms {
		switch m.Name {
		case labels.MetricName:
			p.Name = append(p.Name, m)
			if m.Type == labels.MatchEqual {
				p.StatKey = m.Value
				// Every series has a metric name.
				p.Nothing = p.Nothing || m.Value == ""
			}
			continue
		case labelInstance:
			p.Instance = append(p.Instance, m)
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
		case labelHealth:
			healthMs = append(healthMs, m)
		default:
			if isRelation(m.Name) {
				r, err := newRelation(m)
				if err != nil {
					return nil, err
				}
				p.Relations = append(p.Relations, r)
				p.Narrow = p.Narrow || !r.not
				continue
			}
			if unavailable(m.Name) {
				return nil, fmt.Errorf("unsupported matcher %s: the label %s is not available yet", m, m.Name)
			}
			p.Property = append(p.Property, m)
			continue
		}
		p.Resource = append(p.Resource, m)
		if m.Name != labelState && m.Name != labelHealth && (m.Type == labels.MatchEqual || m.Type == labels.MatchRegexp) && !m.Matches("") {
			p.Narrow = true
		}
	}
	if p.StatKey != "" && !matchAll(p.Name, func(string) string { return p.StatKey }) {
		p.Nothing = true
	}
	// Ops answers a malformed id with an error, but to PromQL it just does not match.
	if ids := p.Query.ResourceID; len(ids) > 0 {
		p.Query.ResourceID = slices.DeleteFunc(ids, func(id string) bool { return !uuid.MatchString(id) })
		p.Nothing = p.Nothing || len(p.Query.ResourceID) == 0
	}
	p.compileState(stateMs)
	p.compileHealth(healthMs)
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

// compileHealth leaves the check to us when the selector asks for resources
// that are not started, because Ops hides those as soon as health is given.
func (p *plan) compileHealth(ms []*labels.Matcher) {
	if len(ms) == 0 {
		return
	}
	var match []string
	for _, h := range healths {
		if matchAll(ms, func(string) string { return h }) {
			match = append(match, h)
		}
	}
	if len(match) == 0 {
		p.Nothing = true
	}
	if !p.Unstarted {
		p.Query.ResourceHealth = match
	}
}

// maxOr is the longest list of alternatives to send. Ops took 1,000 in tests.
const maxOr = 1000

// compileProperties pushes down what one flat AND or OR group can express.
// Whatever is sent must never exclude a resource that PromQL would keep, so
// there is no NOT_EQ, which ignores case, and no CONTAINS, which never matches
// numbers.
func (p *plan) compileProperties() {
	var exact, exist []ops.Condition
	var either *ops.Conditions
	for _, m := range p.Property {
		if strings.HasPrefix(m.Name, tagPrefix) {
			p.compileTag(m)
			continue
		}
		if m.Matches("") {
			continue // also matches a missing property
		}
		var vals []string
		switch m.Type {
		case labels.MatchEqual:
			vals = []string{m.Value}
		case labels.MatchRegexp:
			vals = m.SetMatches()
		}
		var eq []ops.Condition
		for _, v := range vals {
			eq = append(eq, equals(m.Name, v)...)
		}
		if len(eq) == 1 {
			exact = append(exact, eq[0])
			continue
		}
		exist = append(exist, ops.Condition{Key: m.Name, Operator: "EXISTS"})
		if len(eq) > 1 && len(eq) <= maxOr && either == nil {
			either = &ops.Conditions{Conjunction: "OR", Conditions: eq}
		}
	}
	switch {
	case len(exact) == 0 && either != nil:
		p.Query.PropertyConditions = either
	case len(exact)+len(exist) > 0:
		p.Query.PropertyConditions = &ops.Conditions{Conjunction: "AND", Conditions: append(exact, exist...)}
	}
}

// equals returns the conditions for one value. The property may hold text or a
// number, and Ops compares by type.
func equals(key, v string) []ops.Condition {
	c := []ops.Condition{{Key: key, Operator: "EQ", StringValue: &v}}
	if f, err := strconv.ParseFloat(v, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		c = append(c, ops.Condition{Key: key, Operator: "EQ", DoubleValue: &f})
	}
	return c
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
