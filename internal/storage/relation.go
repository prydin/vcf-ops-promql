package storage

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prydin/ops-query/internal/ops"
)

// relations are pseudo-labels that select resources by the name of a related
// one. They are never on a series, because a resource has many relatives.
//
// find is what a resource that matches is to the named one: with __parent__
// given, we look for its children. suggest is the other way around.
var relations = map[string]struct{ find, suggest string }{
	"__parent__":     {"CHILD", "PARENT"},
	"__child__":      {"PARENT", "CHILD"},
	"__ancestor__":   {"DESCENDANT", "ANCESTOR"},
	"__descendant__": {"ANCESTOR", "DESCENDANT"},
}

func isRelation(name string) bool { _, ok := relations[name]; return ok }

// relation is one matcher on a relation.
type relation struct {
	kind  string          // ops relationship type to ask for
	name  *labels.Matcher // = or =~, on the name of the related resource
	label string
	not   bool // leave out the resources that have such a relative
}

// newRelation reads the matcher as "has a relative whose name matches", and !=
// and !~ as "has none", because a resource has many relatives.
func newRelation(m *labels.Matcher) (relation, error) {
	r := relation{kind: relations[m.Name].find, label: m.Name}
	t := m.Type
	switch m.Type {
	case labels.MatchNotEqual:
		t, r.not = labels.MatchEqual, true
	case labels.MatchNotRegexp:
		t, r.not = labels.MatchRegexp, true
	}
	r.name = labels.MustNewMatcher(t, labelResourceName, m.Value)
	if r.name.Matches("") {
		return r, fmt.Errorf("unsupported matcher %s: %s needs the name of a resource", m, m.Name)
	}
	return r, nil
}

// anchors returns the ids of the resources that the relation names. They may
// be in any state but deleted.
func (q *Queryable) anchors(ctx context.Context, r relation) ([]string, error) {
	rq := ops.ResourceQuery{}
	if re := nameRegex([]*labels.Matcher{r.name}); re != "" {
		rq.Regex = []string{re}
	}
	for label, state := range states {
		if label != "deleted" {
			rq.ResourceState = append(rq.ResourceState, state)
		}
	}
	slices.Sort(rq.ResourceState)
	f, err := q.find(ctx, rq, false)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.label, err)
	}
	var out []string
	for _, x := range f.list {
		if r.name.Matches(x.Key.Name) {
			out = append(out, x.ID)
		}
	}
	return out, nil
}

// related returns the resources that match rq and are related to the ids.
func (q *Queryable) related(ctx context.Context, kind string, ids []string, rq ops.ResourceQuery, partial bool) (found, error) {
	account, err := q.Client.Account(ctx)
	if err != nil {
		return found{}, err
	}
	key, err := json.Marshal([]any{account, kind, ids, rq, partial})
	if err != nil {
		return found{}, err
	}
	return q.resources.get(ctx, string(key), cmp.Or(q.ResourceTTL, resourceTTL), q.seen("resources"), func(ctx context.Context) (f found, err error) {
		f.list, f.more, err = q.Client.Related(ctx, kind, ids, rq, q.MaxResources, partial)
		return f, err
	})
}

// candidates returns the resources that Ops finds for the plan.
func (q *Queryable) candidates(ctx context.Context, p *plan, partial bool, warn *annotations.Annotations) (found, error) {
	var out found
	have := false
	keep := func(ids map[string]bool, not bool) {
		out.list = slices.DeleteFunc(slices.Clone(out.list), func(r ops.Resource) bool { return ids[r.ID] == not })
	}
	// Those that must be related come first: Ops then looks at fewer resources.
	for _, not := range []bool{false, true} {
		for _, r := range p.Relations {
			if r.not != not {
				continue
			}
			if not && !have {
				f, err := q.find(ctx, p.Query, partial)
				if err != nil {
					return f, err
				}
				out, have = f, true
			}
			ids, err := q.anchors(ctx, r)
			if err != nil {
				return out, err
			}
			var f found
			if len(ids) > 0 {
				if f, err = q.related(ctx, r.kind, ids, p.Query, partial); err != nil {
					return out, err
				}
			} else {
				warn.Add(fmt.Errorf("%s: no resource has a name that matches %q. Names are case-sensitive", r.label, r.name.Value))
			}
			if !have {
				out, have = f, true
				continue
			}
			set := map[string]bool{}
			for _, x := range f.list {
				set[x.ID] = true
			}
			keep(set, not)
			out.more = out.more || f.more
		}
	}
	if !have {
		return q.find(ctx, p.Query, partial)
	}
	return out, nil
}

// relatedNames suggests values for a relation of the targets.
func (q *Queryable) relatedNames(ctx context.Context, label string, targets []target, warn *annotations.Annotations) ([]string, error) {
	f, err := q.related(ctx, relations[label].suggest, ids(targets), ops.ResourceQuery{ResourceState: []string{states[stateStarted]}}, true)
	if err != nil {
		return nil, err
	}
	if f.more {
		warn.Add(fmt.Errorf("only the names of the first %d related resources are listed", len(f.list)))
	}
	var out []string
	for _, r := range f.list {
		out = append(out, r.Key.Name)
	}
	return out, nil
}
