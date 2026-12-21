package storage

import (
	"maps"
	"testing"
)

func TestParseTags(t *testing.T) {
	for in, want := range map[string]map[string]string{
		"none": {},
		"[]":   {},
		"":     {},
		// From the lab.
		`[{"category":"VCF Imported Cluster","name":"vcf_imported"}]`:                                                                       {"tag:VCF Imported Cluster": "vcf_imported"},
		`[{"category":"Env","name":"test"},{"category":"Env","name":"dev"},{"category":"Env","name":"dev"},{"category":"Team","name":"A"}]`: {"tag:Env": "dev,test", "tag:Team": "A"},
	} {
		if got := parseTags(in); !maps.Equal(got, want) {
			t.Errorf("%s: %v", in, got)
		}
	}
}
