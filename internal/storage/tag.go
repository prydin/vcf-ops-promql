package storage

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prydin/ops-query/internal/ops"
)

const (
	// tagPrefix starts the label of a tag category, e.g. tag:Environment.
	tagPrefix = "tag:"
	// tagProperty has all vSphere tags of a resource as JSON.
	tagProperty = "summary|tagJson"
)

// parseTags returns the tags by category. A resource can have several tags of
// one category. They are then sorted and joined with commas.
func parseTags(s string) map[string]string {
	var list []ops.Tag
	if json.Unmarshal([]byte(s), &list) != nil {
		return nil // "none"
	}
	names := map[string][]string{}
	for _, t := range list {
		if t.Category != "" && t.Name != "" {
			names[t.Category] = append(names[t.Category], t.Name)
		}
	}
	out := map[string]string{}
	for c, n := range names {
		slices.Sort(n)
		out[tagPrefix+c] = strings.Join(slices.Compact(n), ",")
	}
	return out
}

// compileTag narrows the search to one tag. Ops ANDs several, and ignores case.
func (p *plan) compileTag(m *labels.Matcher) {
	if m.Matches("") || len(p.Query.ResourceTag) > 0 {
		return
	}
	t := ops.Tag{Category: strings.TrimPrefix(m.Name, tagPrefix)}
	if m.Type == labels.MatchEqual && !strings.Contains(m.Value, ",") {
		t.Name = m.Value
	}
	p.Query.ResourceTag = []ops.Tag{t}
}

// latestLabels returns the current values of properties and tags by resource
// id.
func (q *Queryable) latestLabels(ctx context.Context, ids, names []string) (map[string]map[string]string, error) {
	keys := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return strings.HasPrefix(n, tagPrefix) })
	if len(keys) == len(names) {
		return q.latestProperties(ctx, ids, keys)
	}
	if !slices.Contains(keys, tagProperty) {
		keys = append(keys, tagProperty)
	}
	props, err := q.latestProperties(ctx, ids, keys)
	if err != nil {
		return nil, err
	}
	out := make(map[string]map[string]string, len(props)) // props is shared
	for id, all := range props {
		m := map[string]string{}
		tags := parseTags(all[tagProperty])
		for _, n := range names {
			v, ok := all[n]
			if strings.HasPrefix(n, tagPrefix) {
				v, ok = tags[n]
			}
			if ok {
				m[n] = v
			}
		}
		out[id] = m
	}
	return out, nil
}

// tagNames returns the labels of all tags on the targets.
func (q *Queryable) tagNames(ctx context.Context, targets []target) ([]string, error) {
	props, err := q.latestProperties(ctx, ids(targets), []string{tagProperty})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range props {
		for n := range parseTags(m[tagProperty]) {
			out = append(out, n)
		}
	}
	return out, nil
}
