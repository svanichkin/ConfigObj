package configobj

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigObjNestingAndValues(t *testing.T) {
	in := strings.NewReader(`
[a]
key1 = 1
[[b]]
key2 = 2
[c]
key3 = 3
`)
	cfg, err := LoadReader(in)
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}

	a := cfg.Section("a")
	if got, ok := a.Get("key1"); !ok || got != "1" {
		t.Fatalf("a.key1=%q ok=%v", got, ok)
	}

	c := cfg.Section("c")
	if got, ok := c.Get("key3"); !ok || got != "3" {
		t.Fatalf("c.key3=%q ok=%v", got, ok)
	}
}

func TestConfigObjListParsing(t *testing.T) {
	in := strings.NewReader(`
[s]
xs = 1, 2, "3,4", '5,6'
empty = ,
single = abc
`)
	cfg, err := LoadReader(in)
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	s := cfg.Section("s")
	got := s.AsList("xs")
	want := []string{"1", "2", "3,4", "5,6"}
	if len(got) != len(want) {
		t.Fatalf("xs len=%d want=%d: %#v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("xs[%d]=%q want=%q", i, got[i], want[i])
		}
	}
	if got := s.AsList("empty"); len(got) != 0 {
		t.Fatalf("empty=%#v want empty list", got)
	}
	if got := s.AsList("single"); len(got) != 1 || got[0] != "abc" {
		t.Fatalf("single=%#v want [abc]", got)
	}
}

func TestConfigObjTripleQuoted(t *testing.T) {
	in := strings.NewReader(`
[s]
ml = """hello
world"""
`)
	cfg, err := LoadReader(in)
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	s := cfg.Section("s")
	got, ok := s.Get("ml")
	if !ok {
		t.Fatalf("missing ml")
	}
	if got != "hello\nworld" {
		t.Fatalf("ml=%q", got)
	}
}

func TestConfigObjInterpolation(t *testing.T) {
	in := strings.NewReader(`
[root]
base = /tmp
path = %(base)s/data
[[child]]
name = x
full = %(path)s/%(name)s
literal = 100%%_ok
`)
	cfg, err := LoadReader(in)
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	root := cfg.Section("root")
	if got, ok := root.Get("path"); !ok || got != "/tmp/data" {
		t.Fatalf("root.path=%q ok=%v", got, ok)
	}

	child := root.Subsection("child")
	if got, ok := child.Get("full"); !ok || got != "/tmp/data/x" {
		t.Fatalf("root.child.full=%q ok=%v", got, ok)
	}
	// For percent-style interpolation, literal '%%' is not special unless used
	// as part of an interpolation token. It should remain as '%%'.
	if got, ok := child.Get("literal"); !ok || got != "100%%_ok" {
		t.Fatalf("root.child.literal=%q ok=%v", got, ok)
	}
}

func TestConfigObjDottedSectionPath(t *testing.T) {
	in := strings.NewReader(`
[a]
[[b]]
key = v
`)
	cfg, err := LoadReader(in)
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	if !cfg.HasSection("a.b") {
		t.Fatalf("expected HasSection(a.b)=true")
	}
	sec := cfg.Section("a.b")
	if got, ok := sec.Get("key"); !ok || got != "v" {
		t.Fatalf("a.b.key=%q ok=%v", got, ok)
	}
}

func TestConfigObjParityWithPythonOracle_Smoke(t *testing.T) {
	// This test uses the bundled Python ConfigObj as an oracle.
	// It is intentionally a smoke test: it catches big semantic drifts.
	cfgText := `
# top c1
# top c2
[a] # sec cmt
key = 1 # inline
list = 1, 2, "3,4", '5,6',
ml = """hello
world"""
[[b]]
path = %(key)s/x
percent = 100%%
`

	pyOut, err := runPythonOracle(cfgText)
	if err != nil {
		t.Skipf("python oracle unavailable: %v", err)
	}

	goCfg, err := LoadReader(strings.NewReader(cfgText))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	// Compare a couple of key behaviours seen in oracle output.
	if got, ok := goCfg.Section("a").Get("key"); !ok || got != "1" {
		t.Fatalf("a.key=%q ok=%v", got, ok)
	}
	if got := goCfg.Section("a").AsList("list"); len(got) != 4 || got[2] != "3,4" || got[3] != "5,6" {
		t.Fatalf("a.list=%#v", got)
	}
	if got, ok := goCfg.Section("a").Subsection("b").Get("path"); !ok || got != "1/x" {
		t.Fatalf("a.b.path=%q ok=%v", got, ok)
	}
	if got, ok := goCfg.Section("a").Subsection("b").Get("percent"); !ok || got != "100%%" {
		t.Fatalf("a.b.percent=%q ok=%v", got, ok)
	}

	var buf bytes.Buffer
	if err := goCfg.writeTo(&buf); err != nil {
		t.Fatalf("writeTo: %v", err)
	}

	// The oracle returns a list of lines; join with '\n' to compare roughly.
	pyWrite, _ := pyOut["write"].([]any)
	var pyJoined strings.Builder
	for i, l := range pyWrite {
		if i > 0 {
			pyJoined.WriteByte('\n')
		}
		pyJoined.WriteString(l.(string))
	}

	// We don't assert byte-for-byte equality yet, but make sure we didn't drop comments.
	out := buf.String()
	if !strings.Contains(out, "# top c1") || !strings.Contains(out, "# top c2") {
		t.Fatalf("expected top comments preserved; got:\n%s", out)
	}
	if len(pyJoined.String()) > 0 && len(out) == 0 {
		t.Fatalf("expected non-empty output")
	}
}

func TestLoadWithOptionsMissingFileDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.ini")
	cfg, err := LoadWithOptions(path, Options{})
	if err != nil {
		t.Fatalf("LoadWithOptions: %v", err)
	}
	if cfg == nil || cfg.root == nil {
		t.Fatalf("unexpected nil config")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing file to remain absent, got %v", err)
	}
}

func TestLoadWithOptionsCreateEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new.ini")
	cfg, err := LoadWithOptions(path, Options{CreateEmpty: ptrBool(true)})
	if err != nil {
		t.Fatalf("LoadWithOptions: %v", err)
	}
	if cfg == nil {
		t.Fatalf("unexpected nil config")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Size() != 0 {
		t.Fatalf("expected empty file, got size %d", info.Size())
	}
}

func TestLoadWithOptionsFileError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.ini")
	_, err := LoadWithOptions(path, Options{FileError: ptrBool(true)})
	if err == nil {
		t.Fatalf("expected error when file_error=true")
	}
	if !strings.Contains(err.Error(), "config file not found") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadReaderWithOptionsConfigspec(t *testing.T) {
	cfgText := "[s]\na = 1\n"
	specText := "[s]\na = any\n"
	specCfg, err := LoadReader(strings.NewReader(specText))
	if err != nil {
		t.Fatalf("LoadReader spec: %v", err)
	}
	cfg, err := LoadReaderWithOptions(strings.NewReader(cfgText), Options{Configspec: specCfg})
	if err != nil {
		t.Fatalf("LoadReaderWithOptions: %v", err)
	}
	if cfg.configspec != specCfg {
		t.Fatalf("expected configspec set on config")
	}
	if cfg.root.configspec != specCfg.root {
		t.Fatalf("expected configspec propagated to root")
	}
	if _, err := cfg.Validate(SimpleVal{}); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
}

func TestValidatePreserveErrors(t *testing.T) {
	cfgText := "[s]\nvalue = bad\n"
	specText := "[s]\nvalue = any\n"
	specCfg, err := LoadReader(strings.NewReader(specText))
	if err != nil {
		t.Fatalf("LoadReader spec: %v", err)
	}
	cfg, err := LoadReader(strings.NewReader(cfgText))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	cfg.SetConfigspec(specCfg)
	res, err := cfg.Validate(failingValidator{})
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if ok, isBool := res.(bool); !isBool || ok != false {
		t.Fatalf("expected bool false for default validation, got %#v", res)
	}

	cfg2, err := LoadReader(strings.NewReader(cfgText))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	cfg2.SetConfigspec(specCfg)
	res2, err := cfg2.Validate(failingValidator{}, ValidateOptions{PreserveErrors: true})
	if err != nil {
		t.Fatalf("Validate preserve errors: %v", err)
	}
	omap2, ok := res2.(map[string]any)
	if !ok {
		t.Fatalf("expected map result for preserve errors, got %T", res2)
	}
	child, ok := omap2["s"].(map[string]any)
	if !ok {
		t.Fatalf("expected section result, got %#v", omap2["s"])
	}
	errVal, ok := child["value"].(error)
	if !ok || errVal == nil || errVal.Error() != "bad value" {
		t.Fatalf("expected preserved error, got %#v", child["value"])
	}
}

func TestValidateCopyDefaults(t *testing.T) {
	cfgText := "[s]\n"
	specText := "[s]\nvalue = any\n"
	specCfg, err := LoadReader(strings.NewReader(specText))
	if err != nil {
		t.Fatalf("LoadReader spec: %v", err)
	}
	cfg, err := LoadReader(strings.NewReader(cfgText))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	cfg.SetConfigspec(specCfg)
	if _, err := cfg.Validate(defaultingValidator{}); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	defs := cfg.Section("s").DefaultsList()
	if len(defs) != 1 || defs[0] != "value" {
		t.Fatalf("expected default marked, got %v", defs)
	}

	cfgCopy, err := LoadReader(strings.NewReader(cfgText))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	cfgCopy.SetConfigspec(specCfg)
	if _, err := cfgCopy.Validate(defaultingValidator{}, ValidateOptions{Copy: true}); err != nil {
		t.Fatalf("Validate copy: %v", err)
	}
	if len(cfgCopy.Section("s").DefaultsList()) != 0 {
		t.Fatalf("expected no defaults with copy, got %v", cfgCopy.Section("s").DefaultsList())
	}
}

type failingValidator struct{}

func (failingValidator) Check(_ string, member any, missing bool) (any, error) {
	if missing {
		return nil, errors.New("missing")
	}
	if str, ok := member.(string); ok && str == "bad" {
		return nil, errors.New("bad value")
	}
	return member, nil
}

func (failingValidator) GetDefaultValue(_ string) (any, error) {
	return nil, errors.New("no default")
}

func (failingValidator) IsMissingValue(err error) bool {
	return err != nil && strings.Contains(err.Error(), "missing")
}

type defaultingValidator struct{}

func (defaultingValidator) Check(_ string, member any, missing bool) (any, error) {
	if missing {
		return "default", nil
	}
	return member, nil
}

func (defaultingValidator) GetDefaultValue(_ string) (any, error) {
	return nil, errors.New("no default")
}

func (defaultingValidator) IsMissingValue(_ error) bool {
	return false
}

func TestLoadReaderWithOptionsIndentType(t *testing.T) {
	cfgText := "[s]\nkey = 1\n"
	indent := ">>>"
	cfg, err := LoadReaderWithOptions(strings.NewReader(cfgText), Options{IndentType: ptrString(indent)})
	if err != nil {
		t.Fatalf("LoadReaderWithOptions: %v", err)
	}
	if cfg.indentType != indent || !cfg.indentTypeSet {
		t.Fatalf("indent type not honored: %q set=%v", cfg.indentType, cfg.indentTypeSet)
	}
}

func TestLoadReaderWithOptionsBOM(t *testing.T) {
	data := append([]byte{0xEF, 0xBB, 0xBF}, []byte("[s]\nkey = 1\n")...)
	cfg, err := LoadReaderWithOptions(bytes.NewReader(data), Options{})
	if err != nil {
		t.Fatalf("LoadReaderWithOptions: %v", err)
	}
	if !cfg.BOM {
		t.Fatalf("expected BOM flag to be set")
	}
	if cfg.encoding != "utf-8" {
		t.Fatalf("expected utf-8 encoding, got %q", cfg.encoding)
	}
	path := filepath.Join(t.TempDir(), "bom.ini")
	if err := cfg.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved file: %v", err)
	}
	if !bytes.HasPrefix(out, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatalf("expected BOM on save; got %x", out[:3])
	}
}

func TestWriteAPI(t *testing.T) {
	cfgText := "[s]\nkey = value\n"
	cfg, err := LoadReader(strings.NewReader(cfgText))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	cfg.BOM = true
	lines, err := cfg.Write()
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("unexpected Write lines: %#v", lines)
	}
	if !strings.HasPrefix(lines[0], "\ufeff") {
		t.Fatalf("expected BOM prefix on first line, got %q", lines[0])
	}
	if strings.TrimPrefix(lines[0], "\ufeff") != "[s]" {
		t.Fatalf("unexpected first line: %q", lines[0])
	}
	if lines[1] != "key = value" {
		t.Fatalf("unexpected second line: %q", lines[1])
	}

	var buf bytes.Buffer
	cfg2, err := LoadReader(strings.NewReader(cfgText))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	cfg2.BOM = true
	if _, err := cfg2.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	out := buf.Bytes()
	if !bytes.HasPrefix(out, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatalf("expected BOM on WriteTo output, got %x", out[:3])
	}
	if !bytes.Contains(out, []byte("key = value")) {
		t.Fatalf("expected key line in WriteTo output, got %q", out)
	}
}

func TestLoadReaderWithOptionsDefaultEncoding(t *testing.T) {
	data := encodeUTF16String("[s]\nkey = x\n", true)
	cfg, err := LoadReaderWithOptions(bytes.NewReader(data), Options{DefaultEncoding: ptrString("utf-16le")})
	if err != nil {
		t.Fatalf("LoadReaderWithOptions: %v", err)
	}
	if cfg.encoding != "utf-16le" {
		t.Fatalf("expected encoding utf-16le, got %q", cfg.encoding)
	}
	sec := cfg.Section("s")
	if got, ok := sec.Get("key"); !ok || got != "x" {
		t.Fatalf("key=%q ok=%v", got, ok)
	}
}

func TestLoadLines(t *testing.T) {
	lines := []string{"[s]", "key = one"}
	cfg, err := LoadLines(lines)
	if err != nil {
		t.Fatalf("LoadLines: %v", err)
	}
	if got, ok := cfg.Section("s").Get("key"); !ok || got != "one" {
		t.Fatalf("expected key=one, got %q ok=%v", got, ok)
	}
}

func TestLoadFromMap(t *testing.T) {
	data := map[string]any{
		"root": map[string]any{
			"alpha": "value",
			"items": []string{"a", "b"},
			"nested": map[string]any{
				"child": "leaf",
			},
		},
		"scalar": "top",
	}
	cfg, err := LoadFromMap(data)
	if err != nil {
		t.Fatalf("LoadFromMap: %v", err)
	}
	if got, ok := cfg.Section("root").Get("alpha"); !ok || got != "value" {
		t.Fatalf("root.alpha=%q ok=%v", got, ok)
	}
	if list := cfg.Section("root").AsList("items"); len(list) != 2 || list[0] != "a" || list[1] != "b" {
		t.Fatalf("root.items=%v", list)
	}
	if got, ok := cfg.Section("root.nested").Get("child"); !ok || got != "leaf" {
		t.Fatalf("nested.child=%q ok=%v", got, ok)
	}
	if got, ok := cfg.Section("").Get("scalar"); !ok || got != "top" {
		t.Fatalf("scalar=%q ok=%v", got, ok)
	}
}

func TestConfigObjConstructorVariants(t *testing.T) {
	t.Run("nil creates empty config", func(t *testing.T) {
		cfg, err := ConfigObj(nil)
		if err != nil {
			t.Fatalf("ConfigObj(nil): %v", err)
		}
		if cfg == nil || cfg.root == nil {
			t.Fatalf("expected empty config, got %#v", cfg)
		}
	})

	t.Run("lines", func(t *testing.T) {
		cfg, err := ConfigObj([]string{"[s]", "key = one"})
		if err != nil {
			t.Fatalf("ConfigObj(lines): %v", err)
		}
		if got, ok := cfg.Section("s").Get("key"); !ok || got != "one" {
			t.Fatalf("key=%q ok=%v", got, ok)
		}
	})

	t.Run("string map", func(t *testing.T) {
		cfg, err := ConfigObj(map[string]string{"key": "value"})
		if err != nil {
			t.Fatalf("ConfigObj(map[string]string): %v", err)
		}
		if got, ok := cfg.Section("").Get("key"); !ok || got != "value" {
			t.Fatalf("key=%q ok=%v", got, ok)
		}
	})

	t.Run("any map", func(t *testing.T) {
		cfg, err := ConfigObj(map[string]any{"s": map[string]any{"key": "value"}})
		if err != nil {
			t.Fatalf("ConfigObj(map[string]any): %v", err)
		}
		if got, ok := cfg.Section("s").Get("key"); !ok || got != "value" {
			t.Fatalf("key=%q ok=%v", got, ok)
		}
	})

	t.Run("reader", func(t *testing.T) {
		cfg, err := ConfigObj(strings.NewReader("[s]\nkey = value\n"))
		if err != nil {
			t.Fatalf("ConfigObj(reader): %v", err)
		}
		if got, ok := cfg.Section("s").Get("key"); !ok || got != "value" {
			t.Fatalf("key=%q ok=%v", got, ok)
		}
	})

	t.Run("clone from config", func(t *testing.T) {
		src, err := LoadReader(strings.NewReader("[s]\nkey = original\n"))
		if err != nil {
			t.Fatalf("LoadReader: %v", err)
		}
		clone, err := ConfigObj(src)
		if err != nil {
			t.Fatalf("ConfigObj(config): %v", err)
		}
		if err := clone.Section("s").SetAny("key", "changed"); err != nil {
			t.Fatalf("clone SetAny: %v", err)
		}
		if got, _ := src.Section("s").Get("key"); got != "original" {
			t.Fatalf("source changed: %q", got)
		}
	})
}

func TestConfigObjUnsupportedType(t *testing.T) {
	if _, err := ConfigObj(123); err == nil {
		t.Fatal("expected error for unsupported type")
	}
}

func TestConfigIsMapLikeAtRoot(t *testing.T) {
	cfg, err := ConfigObj(nil)
	if err != nil {
		t.Fatalf("ConfigObj(nil): %v", err)
	}

	cfg.Set("name", "alice")
	if err := cfg.SetAny("items", []string{"a", "b"}); err != nil {
		t.Fatalf("SetAny items: %v", err)
	}
	if err := cfg.SetAny("nested", map[string]any{"child": "leaf"}); err != nil {
		t.Fatalf("SetAny nested: %v", err)
	}

	if got, ok := cfg.Get("name"); !ok || got != "alice" {
		t.Fatalf("name=%q ok=%v", got, ok)
	}
	if got := cfg.AsList("items"); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("items=%v", got)
	}
	if !cfg.HasKey("name") {
		t.Fatal("expected name key at root")
	}

	dict := cfg.Dict()
	if dict["name"] != "alice" {
		t.Fatalf("dict[name]=%v", dict["name"])
	}
	nested, ok := dict["nested"].(map[string]any)
	if !ok || nested["child"] != "leaf" {
		t.Fatalf("dict[nested]=%#v", dict["nested"])
	}

	if !cfg.Delete("name") {
		t.Fatal("expected Delete(name)=true")
	}
	if _, ok := cfg.Get("name"); ok {
		t.Fatal("expected deleted root key")
	}
}

func TestCloneConfig(t *testing.T) {
	cfg, err := LoadReader(strings.NewReader("[s]\nkey = original\n"))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	spec, err := LoadReader(strings.NewReader("[s]\nkey = any\n"))
	if err != nil {
		t.Fatalf("LoadReader spec: %v", err)
	}
	cfg.SetConfigspec(spec)
	cfg.BOM = true

	clone, err := CloneConfig(cfg)
	if err != nil {
		t.Fatalf("CloneConfig: %v", err)
	}
	if clone.configspec == nil {
		t.Fatalf("expected configspec on clone")
	}
	if got, ok := clone.Section("s").Get("key"); !ok || got != "original" {
		t.Fatalf("clone key=%q ok=%v", got, ok)
	}
	if err := clone.Section("s").SetAny("key", "new"); err != nil {
		t.Fatalf("SetAny on clone: %v", err)
	}
	if got, _ := cfg.Section("s").Get("key"); got != "original" {
		t.Fatalf("original changed: %q", got)
	}
}

func TestSectionDictMergeRenameWalkRestore(t *testing.T) {
	cfg, err := LoadReader(strings.NewReader("[s]\nfoo = init\n[[child]]\nbar = one\n"))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	s := cfg.Section("s")

	dict := s.Dict()
	if dict["foo"] != "init" {
		t.Fatalf("dict foo=%v", dict["foo"])
	}
	if child, ok := dict["child"].(map[string]any); !ok || child["bar"] != "one" {
		t.Fatalf("child dict mismatch: %#v", child)
	}

	s.Merge(map[string]any{
		"foo": "merge",
		"child": map[string]any{
			"bar":   "merged",
			"extra": "value",
		},
	})
	if got, ok := s.Get("foo"); !ok || got != "merge" {
		t.Fatalf("merge failed foo=%q ok=%v", got, ok)
	}
	child := cfg.Section("s.child")
	if got, ok := child.Get("bar"); !ok || got != "merged" {
		t.Fatalf("merge child bar=%q ok=%v", got, ok)
	}

	if err := s.Rename("foo", "alpha"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, ok := s.Get("foo"); ok {
		t.Fatalf("old key still exists")
	}
	if got, ok := s.Get("alpha"); !ok || got != "merge" {
		t.Fatalf("rename target invalid: %q ok=%v", got, ok)
	}

	res, err := s.Walk(func(section *Section, key string) (any, error) {
		return key, nil
	}, true, false)
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if res["alpha"] != "alpha" {
		t.Fatalf("walk scalar result")
	}
	sub, ok := res["child"].(map[string]any)
	if !ok {
		t.Fatalf("walk section result missing")
	}
	if _, ok := sub["bar"]; !ok {
		t.Fatalf("walk child missing bar")
	}

	s.n.defaultValues["alpha"] = "defval"
	child.n.defaultValues["bar"] = "childdef"
	s.n.defaults = nil
	child.n.defaults = nil
	if _, err := s.RestoreDefault("alpha"); err != nil {
		t.Fatalf("restore default: %v", err)
	}
	if got, _ := s.Get("alpha"); got != "defval" {
		t.Fatalf("restore value=%q", got)
	}
	s.RestoreDefaults()
	if got, _ := child.Get("bar"); got != "childdef" {
		t.Fatalf("restore child=%q", got)
	}
}

func TestSectionGetValue(t *testing.T) {
	cfg, err := LoadReader(strings.NewReader("[s]\na = 1\nlist = 1, %(a)s\n"))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	s := cfg.Section("s")
	val, ok := s.GetValue("list")
	if !ok {
		t.Fatalf("missing list")
	}
	arr, ok := val.([]string)
	if !ok {
		t.Fatalf("expected []string, got %#v", val)
	}
	if len(arr) != 2 || arr[1] != "1" {
		t.Fatalf("list interpolation failed: %#v", arr)
	}
	val, _ = s.GetValue("a")
	if str, ok := val.(string); !ok || str != "1" {
		t.Fatalf("scalar value=%#v", val)
	}

	unreprCfg, err := LoadReaderWithOptions(strings.NewReader("[s]\nint = 1\nnone = None\n"), Options{Unrepr: ptrBool(true)})
	if err != nil {
		t.Fatalf("LoadReaderWithOptions: %v", err)
	}
	sec := unreprCfg.Section("s")
	val, _ = sec.GetValue("int")
	if _, ok := val.(int64); !ok {
		t.Fatalf("expected int64 for unrepr int, got %#v", val)
	}
	val, _ = sec.GetValue("none")
	if val != nil {
		t.Fatalf("expected nil for None, got %#v", val)
	}
}

func TestSetAnyUnreprDictValue(t *testing.T) {
	cfg, err := LoadReaderWithOptions(strings.NewReader("[s]\n"), Options{Unrepr: ptrBool(true)})
	if err != nil {
		t.Fatalf("LoadReaderWithOptions: %v", err)
	}
	sec := cfg.Section("s")
	dict := map[string]any{"alpha": "a", "num": 42}
	if err := sec.SetAny("value", dict); err != nil {
		t.Fatalf("SetAny: %v", err)
	}
	if cfg.HasSection("s.value") {
		t.Fatalf("dict turned into section")
	}
	val, ok := sec.GetValue("value")
	if !ok {
		t.Fatalf("missing value")
	}
	if _, ok := val.(pyDict); !ok {
		t.Fatalf("expected pyDict, got %#v", val)
	}
	var buf bytes.Buffer
	if err := cfg.writeTo(&buf); err != nil {
		t.Fatalf("writeTo: %v", err)
	}
	if !strings.Contains(buf.String(), "value = {") {
		t.Fatalf("expected dict in output, got: %q", buf.String())
	}
}

func TestConfigResetReload(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.ini")
	if err := os.WriteFile(path, []byte("[s]\nkey = orig\n"), 0o666); err != nil {
		t.Fatalf("write: %v", err)
	}
	cfg, err := LoadWithOptions(path, Options{})
	if err != nil {
		t.Fatalf("LoadWithOptions: %v", err)
	}
	cfg.Section("s").Set("key", "changed")
	if err := cfg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got, _ := cfg.Section("s").Get("key"); got != "orig" {
		t.Fatalf("reload value=%q", got)
	}

	noFile, err := LoadReader(strings.NewReader("[s]\nkey = 1\n"))
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	if err := noFile.Reload(); err == nil {
		t.Fatalf("expected reload error without filename")
	}

	cfg.Reset()
	if len(cfg.Sections()) != 0 {
		t.Fatalf("reset sections left %d entries", len(cfg.Sections()))
	}
}

func TestParseErrorsAggregated(t *testing.T) {
	cfgText := "[s]\nx = 1,,2\n[[[b]]]\ny = 1\n"
	_, err := LoadReaderWithOptions(strings.NewReader(cfgText), Options{})
	if err == nil {
		t.Fatalf("expected error from invalid input")
	}
	var parseErr *ParseErrorsError
	if !errors.As(err, &parseErr) {
		t.Fatalf("expected ParseErrorsError, got %T", err)
	}
	if len(parseErr.Errors) < 2 {
		t.Fatalf("expected multiple errors, got %d", len(parseErr.Errors))
	}
}

func runPythonOracle(cfgText string) (map[string]any, error) {
	cmd := exec.Command("python3", "configobj_oracle_test.py")
	cmd.Dir = filepath.Join("testdata", "oracle")
	cmd.Stdin = strings.NewReader(cfgText)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, err
	}
	return payload, nil
}
