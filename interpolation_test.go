package configobj

import (
	"errors"
	"strings"
	"testing"
)

func TestInterpolationTemplate(t *testing.T) {
	opts := Options{InterpolationName: "template"}
	cfg, err := LoadReaderWithOptions(strings.NewReader(`
[root]
dir = /tmp
path = $dir/data
literal = $$dir
`), opts)
	if err != nil {
		t.Fatalf("LoadReaderWithOptions: %v", err)
	}
	sec := cfg.Section("root")
	if got, ok := sec.Get("path"); !ok || got != "/tmp/data" {
		t.Fatalf("path=%q ok=%v", got, ok)
	}
	if got, ok := sec.Get("literal"); !ok || got != "$dir" {
		t.Fatalf("literal=%q ok=%v", got, ok)
	}
}

func TestInterpolationErrors(t *testing.T) {
	cfg, err := LoadReader(strings.NewReader(`
[root]
a = %(missing)s
`))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	sec := cfg.Section("root")
	_, err = cfg.interpolateValue(sec.n, "a", "%(missing)s")
	var miss *MissingInterpolationOption
	if !errors.As(err, &miss) {
		t.Fatalf("expected MissingInterpolationOption, got %v", err)
	}

	cfgLoop, err := LoadReader(strings.NewReader(`
[root]
a = %(b)s
b = %(a)s
`))
	if err != nil {
		t.Fatalf("LoadReader loop: %v", err)
	}
	loopSec := cfgLoop.Section("root")
	_, err = cfgLoop.interpolateValue(loopSec.n, "a", "%(b)s")
	var loop *InterpolationLoopError
	if !errors.As(err, &loop) {
		t.Fatalf("expected InterpolationLoopError, got %v", err)
	}
}
