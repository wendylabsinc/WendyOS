package sensorlink_test

import (
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
)

func TestParseComposedSchema(t *testing.T) {
	schema := "[cpu_temp@0:wendy.temperature.celsius.f32le.v1," +
		"ambient_temp@32:wendy.temperature.celsius.f32le.v1," +
		"encoder@64.12:wendy.raw.i32le.v1,push_button@76.1:wendy.raw.bool.v1]"
	want := []sensorlink.ComposedField{
		{Name: "cpu_temp", Index: 0, Length: 0, Schema: "wendy.temperature.celsius.f32le.v1"},
		{Name: "ambient_temp", Index: 32, Length: 0, Schema: "wendy.temperature.celsius.f32le.v1"},
		{Name: "encoder", Index: 64, Length: 12, Schema: "wendy.raw.i32le.v1"},
		{Name: "push_button", Index: 76, Length: 1, Schema: "wendy.raw.bool.v1"},
	}
	fields, err := sensorlink.ParseComposedSchema(schema)
	if err != nil {
		t.Fatal(err)
	}
	if len(fields) != len(want) {
		t.Fatalf("fields = %+v, want %+v", fields, want)
	}
	for i := range want {
		if fields[i] != want[i] {
			t.Errorf("field %d = %+v, want %+v", i, fields[i], want[i])
		}
	}
}

func TestParseComposedSchemaRejects(t *testing.T) {
	for _, schema := range []string{
		"",
		"wendy.imu.v1",
		"[]",
		"[a@0:wendy.raw.bool.v1",
		"a@0:wendy.raw.bool.v1]",
		"[a:wendy.raw.bool.v1]",
		"[a@0]",
		"[@0:wendy.raw.bool.v1]",
		"[a@0:]",
		"[ @0:wendy.raw.bool.v1]",
		"[a@0:wendy.raw. bool.v1]",
		"[a@x:wendy.raw.bool.v1]",
		"[a@:wendy.raw.bool.v1]",
		"[a@1.:wendy.raw.bool.v1]",
		"[a@.1:wendy.raw.bool.v1]",
		"[a@5.0:wendy.raw.bool.v1]",
		"[a@+1:wendy.raw.bool.v1]",
		"[a@-1:wendy.raw.bool.v1]",
		"[a@0.-1:wendy.raw.bool.v1]",
		"[a@2147483648:wendy.raw.bool.v1]",
		"[a@0:wendy.raw.bool.v1,]",
		"[a@0:wendy.raw.bool.v1,a@8:wendy.raw.bool.v1]",
	} {
		if fields, err := sensorlink.ParseComposedSchema(schema); err == nil {
			t.Errorf("ParseComposedSchema(%q) = %+v, want an error", schema, fields)
		}
	}
}
