package configobj

import (
	"reflect"
	"strings"
	"testing"
)

type defaultValidator struct{}

func (defaultValidator) Check(_ string, _ any, missing bool) (any, error) {
	if missing {
		return "default", nil
	}
	return nil, nil
}

func TestSectionDictBehavior(t *testing.T) {
	cfg, err := LoadReader(strings.NewReader("[root]\n"))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	sec := cfg.Section("root")
	if err := sec.SetAny("list", []string{"a", "b"}); err != nil {
		t.Fatalf("SetAny list: %v", err)
	}
	got, ok := sec.GetAny("list")
	if !ok {
		t.Fatalf("missing list")
	}
	list, _ := got.([]string)
	if !reflect.DeepEqual(list, []string{"a", "b"}) {
		t.Fatalf("list=%v", list)
	}
	if len(sec.ScalarsList()) != 1 {
		t.Fatalf("scalars list=%v", sec.ScalarsList())
	}
	if !sec.Delete("list") {
		t.Fatalf("delete failed")
	}
	if len(sec.ScalarsList()) != 0 {
		t.Fatalf("expected empty scalars")
	}
	if err := sec.SetAny("nested", map[string]any{"key": "value"}); err != nil {
		t.Fatalf("SetAny nested: %v", err)
	}
	if !cfg.HasSection("root.nested") {
		t.Fatalf("nested section missing")
	}
	nested := cfg.Section("root.nested")
	if got, ok := nested.Get("key"); !ok || got != "value" {
		t.Fatalf("nested.key=%q ok=%v", got, ok)
	}
}

func TestSectionDefaultsTracking(t *testing.T) {
	cfg, err := LoadReader(strings.NewReader("[root]\n"))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	spec, err := LoadReader(strings.NewReader("[root]\nmissing = any\n"))
	if err != nil {
		t.Fatalf("LoadReader spec: %v", err)
	}
	cfg.SetConfigspec(spec)
	if _, err := cfg.Validate(defaultValidator{}); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	root := cfg.Section("root")
	if got := root.DefaultsList(); !reflect.DeepEqual(got, []string{"missing"}) {
		t.Fatalf("defaults=%v", got)
	}
	if val, ok := root.DefaultValuesMap()["missing"]; !ok || val != "default" {
		t.Fatalf("default value=%v ok=%v", val, ok)
	}
}

func TestSectionSetAnyStringify(t *testing.T) {
	opts := Options{Stringify: ptrBool(false)}
	cfg, err := LoadReaderWithOptions(strings.NewReader("[root]\n"), opts)
	if err != nil {
		t.Fatalf("LoadReaderWithOptions: %v", err)
	}
	if err := cfg.Section("root").SetAny("key", 42); err == nil {
		t.Fatalf("expected error when stringify=false")
	}
}
