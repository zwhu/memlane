package bridge

import (
	"strings"
	"testing"
)

func TestValidateOutputReportsOnlySchemaLocations(t *testing.T) {
	var schema map[string]any
	err := decode([]byte(`{"type":"object","properties":{"records":{"type":"array","items":{"type":"object","properties":{
		"identifier":{"type":"string","enum":["allowed"]}},"required":["identifier"],"additionalProperties":false}}},
		"required":["records"],"additionalProperties":false}`), &schema)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ raw, want string }{
		{`{"records":[{"identifier":"allowed"},{"identifier":"private value"}]}`, "records[1].identifier"},
		{`{"records":[{"private-key":"allowed","identifier":"allowed"}]}`, "records[0]"},
	} {
		_, err := ValidateOutput(test.raw, schema, schema, 0)
		if err == nil {
			t.Fatal("accepted the invalid response")
		}
		fault := outputSchemaFault("codex_schema_failed", err)
		if fault.OutputSchemaLocation() != test.want || !ValidOutputSchemaLocation(fault.OutputSchemaLocation()) ||
			strings.Contains(fault.Error(), "private") {
			t.Fatal(fault.Error(), fault.OutputSchemaLocation())
		}
	}
}
