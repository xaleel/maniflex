package maniflex

import (
	"encoding/json"
	"strings"
	"testing"
)

type oasEncrypted struct {
	BaseModel
	Name string `json:"name" db:"name" mfx:"filterable,sortable"`
	SSN  string `json:"secretfield" db:"ssn" mfx:"encrypted,filterable,sortable"`
}

// The spec must not offer what a query refuses.
func TestOpenAPI_OffersNoQueriesByEncryptedFields(t *testing.T) {
	s := New(Config{})
	s.MustRegister(oasEncrypted{}, ModelConfig{AggregateEnabled: true})
	spec := GenerateSpec(s.Registry(), &s.cfg, nil, nil)
	checked := 0
	for path, item := range spec.Paths {
		if item.Get == nil {
			continue
		}
		for _, p := range item.Get.Parameters {
			raw, _ := json.Marshal(p)
			if strings.Contains(string(raw), "secretfield") {
				t.Errorf("GET %s, parameter %s offers the encrypted field: %s", path, p.Name, p.Description)
			}
			if p.Name == "sort" || p.Name == "filter" || p.Name == "aggregate" {
				checked++
			}
		}
	}
	if checked < 3 {
		t.Fatalf("checked %d of the sort, filter and aggregate parameters", checked)
	}
}
