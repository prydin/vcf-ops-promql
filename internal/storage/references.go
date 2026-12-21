package storage

import (
	"context"
	"maps"
	"slices"

	"github.com/prometheus/prometheus/promql/parser"
)

type referencedKey struct{}

// WithReferencedLabels makes Select attach the properties that the query
// mentions as labels. Attaching every property would be slow and unreadable.
func WithReferencedLabels(ctx context.Context, e parser.Expr) context.Context {
	return context.WithValue(ctx, referencedKey{}, referencedLabels(e))
}

// referencedLabels returns the names of all labels that can affect the result.
func referencedLabels(e parser.Expr) []string {
	names := map[string]bool{}
	add := func(ns ...string) {
		for _, n := range ns {
			names[n] = true
		}
	}
	// text adds the string arguments from position i on.
	text := func(args parser.Expressions, i int) {
		for ; i < len(args); i++ {
			if s, ok := args[i].(*parser.StringLiteral); ok {
				add(s.Val)
			}
		}
	}
	parser.Inspect(e, func(n parser.Node, _ []parser.Node) error {
		switch x := n.(type) {
		case *parser.VectorSelector:
			for _, m := range x.LabelMatchers {
				add(m.Name)
			}
		case *parser.AggregateExpr:
			add(x.Grouping...)
		case *parser.BinaryExpr:
			if x.VectorMatching != nil {
				add(x.VectorMatching.MatchingLabels...)
				add(x.VectorMatching.Include...)
			}
		case *parser.Call:
			switch x.Func.Name {
			case "label_replace": // v, dst, replacement, src, regex
				text(x.Args[:min(4, len(x.Args))], 3)
			case "label_join": // v, dst, separator, src...
				text(x.Args, 3)
			case "sort_by_label", "sort_by_label_desc":
				text(x.Args, 1)
			}
		}
		return nil
	})
	return slices.Sorted(maps.Keys(names))
}
