package api

import (
	"slices"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
)

// typedSearch rewrites the metric name pattern that Grafana's search boxes
// send, and returns the lower-case start of the text that was typed.
//
// Grafana puts ".*" around each typed word but does not escape the text. In Ops
// names "|" is a separator, so "cpu|" becomes ".*cpu|.*", which matches every
// name, and "cpu|usage" becomes ".*cpu|usage.*", which misses cpu|usage_average.
// Patterns with any other regex syntax, or with ".*" around the "|" as in
// ".*cpu.*|.*mem.*", are written by hand and stay as they are.
func typedSearch(sel []*labels.Matcher) ([]*labels.Matcher, string) {
	for i, m := range sel {
		if m.Name != labels.MetricName || m.Type != labels.MatchRegexp {
			continue
		}
		pattern, ignoreCase := strings.CutPrefix(m.Value, "(?i)")
		body, ok1 := strings.CutPrefix(pattern, ".*")
		body, ok2 := strings.CutSuffix(body, ".*")
		if !ok1 || !ok2 || body == "" {
			continue
		}
		words := strings.Split(body, ".*")
		for j, w := range words {
			if strings.ContainsAny(w, `\^$*+?()[]{}`) || j > 0 && strings.HasPrefix(w, "|") {
				return sel, ""
			}
			words[j] = strings.ReplaceAll(w, "|", `\|`)
		}
		start := strings.ToLower(strings.Split(body, ".*")[0])
		pattern = ".*" + strings.Join(words, ".*") + ".*"
		if ignoreCase {
			pattern = "(?i)" + pattern
		}
		sel = slices.Clone(sel)
		sel[i] = labels.MustNewMatcher(labels.MatchRegexp, labels.MetricName, pattern)
		return sel, start
	}
	return sel, ""
}

// startingFirst moves the names that start with the typed text to the top.
// Otherwise cpu|usage_average comes after OnlineCapacityAnalytics|cpu|demand.
func startingFirst(names []string, start string) {
	if start == "" {
		return
	}
	rank := func(n string) int {
		if strings.HasPrefix(strings.ToLower(n), start) {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(names, func(a, b string) int { return rank(a) - rank(b) })
}
