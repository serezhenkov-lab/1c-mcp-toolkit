package rdpreport

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReportContract(t *testing.T) {
	var d Definition
	if e := json.Unmarshal([]byte(`{"task":"fixture","version":"1","action":"filter_csv_v1","result":"csv","input":"sample.csv","fields":[{"name":"type","role":"level","type":"enum","choices":["info"]},{"name":"n","role":"limit","type":"integer","min":1,"max":5,"default":2},{"name":"full","role":"summary","type":"boolean","default":false}]}`), &d); e != nil {
		t.Fatal(e)
	}
	d.SHA = Sum([]byte("info,1"))
	def, e := d.Compile()
	if e != nil {
		t.Fatal(e)
	}
	q, e := def.Bind(map[string]json.RawMessage{"type": json.RawMessage(`"info"`)})
	if e != nil || !def.Matches(q) || q.Values.Summary || q.Values.Limit != 2 {
		t.Fatal("defaults")
	}
	for _, raw := range []string{"info,=SUM()", "info,1\nwarn,3,4", "\n", "a,1\ninfo,-2", "info,01", "=X,1", "info,123e3", strings.Repeat("info,1\n", 10000)} {
		if _, _, e := Render([]byte(raw), q); e == nil {
			t.Fatal("malformed CSV")
		}
	}
	for _, tc := range []func(*Definition){
		func(d *Definition) { d.Action = "powershell" },
		func(d *Definition) { d.Fields[0].Name = "n" },
		func(d *Definition) { d.Fields[1].Max = 101 },
		func(d *Definition) { d.Fields[1].Default = json.RawMessage("null") },
		func(d *Definition) { d.Fields[2].Default = json.RawMessage("1") },
		func(d *Definition) { d.Input = "../sample.csv" },
		func(d *Definition) { d.Version = "private" },
		func(d *Definition) { d.ID = "demo_bat" },
	} {
		bad := d
		bad.Fields = append([]Field(nil), d.Fields...)
		tc(&bad)
		if _, e := bad.Compile(); e == nil {
			t.Fatal("unsafe definition")
		}
	}
}
