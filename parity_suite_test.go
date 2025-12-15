package configobj

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type oraclePayload struct {
	OK          bool            `json:"ok"`
	Oracle      string          `json:"oracle_version"`
	IndentType  string          `json:"indent_type"`
	Initial     []string        `json:"initial_comment"`
	Final       []string        `json:"final_comment"`
	Tree        *oracleSection  `json:"tree"`
	Write       []string        `json:"write"`
	Validate    any             `json:"validate"`
	Flatten     any             `json:"flatten_errors"`
	ExtraValues any             `json:"extra_values"`
	Error       *oracleError    `json:"error"`
	Raw         json.RawMessage `json:"-"`
	Other       map[string]any  `json:"-"`
}

type oracleError struct {
	Type       string `json:"type"`
	Message    string `json:"message"`
	LineNumber any    `json:"line_number"`
	Line       any    `json:"line"`
}

type oracleSection struct {
	Name          any              `json:"name"`
	Depth         int              `json:"depth"`
	Scalars       []string         `json:"scalars"`
	Sections      []string         `json:"sections"`
	Comments      map[string]any   `json:"comments"`
	Inline        map[string]any   `json:"inline_comments"`
	Initial       []string         `json:"initial_comment"`
	Final         []string         `json:"final_comment"`
	Values        map[string]any   `json:"values"`
	Other         map[string]any   `json:"-"`
	CommentsTyped map[string][]any `json:"-"`
}

func runOracle(t *testing.T, cfgText string) oraclePayload {
	t.Helper()
	cmd := exec.Command("python3", "configobj_oracle_test.py")
	cmd.Dir = filepath.Join("testdata", "oracle")
	cmd.Stdin = strings.NewReader(cfgText)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("oracle failed: %v\n%s", err, string(out))
	}
	var payload oraclePayload
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("oracle json: %v\n%s", err, string(out))
	}
	return payload
}

func runOracleWithSpec(t *testing.T, cfgText string, specText string) oraclePayload {
	t.Helper()
	return runOracle(t, cfgText+"\n---CONFIGSPEC---\n"+specText)
}

func runOracleUnrepr(t *testing.T, cfgText string) oraclePayload {
	t.Helper()
	return runOracle(t, "#!unrepr\n"+cfgText)
}

func dumpGoSection(n *sectionNode) map[string]any {
	name := any(n.name)
	if n.depth == 0 && n.name == "" {
		name = nil
	}
	copiedScalars := make([]string, 0, len(n.scalarsOrder))
	copiedScalars = append(copiedScalars, n.scalarsOrder...)
	copiedSections := make([]string, 0, len(n.sectionsOrder))
	copiedSections = append(copiedSections, n.sectionsOrder...)
	copiedInitial := make([]string, 0, len(n.initialComment))
	copiedInitial = append(copiedInitial, n.initialComment...)
	copiedFinal := make([]string, 0, len(n.finalComment))
	copiedFinal = append(copiedFinal, n.finalComment...)
	out := map[string]any{
		"name":            name,
		"depth":           n.depth,
		"scalars":         copiedScalars,
		"sections":        copiedSections,
		"comments":        map[string]any{},
		"inline_comments": map[string]any{},
		"initial_comment": copiedInitial,
		"final_comment":   copiedFinal,
		"values":          map[string]any{},
	}
	for k, v := range n.comments {
		lines := make([]any, 0, len(v))
		for _, l := range v {
			lines = append(lines, l)
		}
		out["comments"].(map[string]any)[k] = lines
	}
	for k, v := range n.inlineComments {
		if v == "" {
			out["inline_comments"].(map[string]any)[k] = nil
		} else {
			out["inline_comments"].(map[string]any)[k] = v
		}
	}
	for _, k := range n.scalarsOrder {
		v, ok := n.keys[k]
		if !ok {
			continue
		}
		if v.kind == valueList {
			arr := make([]any, 0, len(v.list))
			for _, it := range v.list {
				arr = append(arr, it)
			}
			out["values"].(map[string]any)[k] = arr
		} else {
			out["values"].(map[string]any)[k] = v.scalar
		}
	}
	for _, sname := range n.sectionsOrder {
		child, ok := n.sections[sname]
		if !ok {
			continue
		}
		out["values"].(map[string]any)[sname] = dumpGoSection(child)
	}
	return out
}

func dumpGoSectionInterpolated(cfg *Config, n *sectionNode) (map[string]any, error) {
	out := dumpGoSection(n)
	values := out["values"].(map[string]any)
	for _, k := range n.scalarsOrder {
		v, ok := n.keys[k]
		if !ok || v.kind != valueScalar {
			continue
		}
		if cfg != nil && cfg.interpolation {
			resolved, err := interpolatePercent(cfg, n, k, v.scalar)
			if err != nil {
				return nil, err
			}
			values[k] = resolved
		}
	}
	for _, sname := range n.sectionsOrder {
		child, ok := n.sections[sname]
		if !ok {
			continue
		}
		secDump, err := dumpGoSectionInterpolated(cfg, child)
		if err != nil {
			return nil, err
		}
		values[sname] = secDump
	}
	return out, nil
}

func TestParityScore_WithPythonOracle(t *testing.T) {
	type tc struct {
		name string
		in   string
	}
	cases := []tc{
		{"smoke_basic", "[a]\nkey = 1\n"},
		{"nested", "[a]\n[[b]]\nkey = v\n"},
		{"comments", "# c1\n[a] # sec\nkey = 1 # inline\n# tail\n"},
		{"list_basic", "[s]\nxs = 1, 2, \"3,4\", '5,6'\n"},
		{"list_empty", "[s]\nempty = ,\n"},
		{"list_trailing_comma", "[s]\nxs = 1,2,\n"},
		{"list_error_double_comma", "[s]\nxs = 1,,2\n"},
		{"list_error_blank_item", "[s]\nxs = 1, ,2\n"},
		{"quoted_comma_scalar", "[s]\nx = \"a,b\"\n"},
		{"quoted_escapes_double", "[s]\nx = \"x\\\"y\"\n"},
		{"quoted_escapes_single", "[s]\nx = 'x\\'y'\n"},
		{"triple_quoted", "[s]\nml = \"\"\"hello\nworld\"\"\"\n"},
		{"interpolation", "[r]\nbase = /tmp\npath = %(base)s/x\n"},
		{"interpolation_nested", "[r]\nbase=/tmp\n[[c]]\nname=x\nfull=%(base)s/%(name)s\n"},
		{"interpolation_loop", "[s]\na=%(b)s\nb=%(a)s\n"},

		// Whitespace and quoting edge-cases.
		{"spaces_around_equals", "[s]\nkey\t =\t value\n"},
		{"leading_trailing_space_in_key", "[s]\n\" key \" = v\n"},
		{"hash_in_quoted_double", "[s]\nx = \"1#2\"\n"},
		{"hash_in_quoted_single", "[s]\nx = '1#2'\n"},
		{"hash_in_unquoted_value_splits", "[s]\nx = 1#2\n"},
		{"hash_in_value_with_backslash", "[s]\nx = 1\\#2\n"},

		// Sections / nesting errors.
		{"section_too_nested", "[a]\n[[[b]]]\nkey=1\n"},
		{"section_depth_mismatch", "[[a]\nkey=1\n"},
		{"duplicate_section", "[a]\nkey=1\n[a]\nkey2=2\n"},
		{"duplicate_key", "[a]\nkey=1\nkey=2\n"},

		// Invalid lines.
		{"invalid_line_no_equals", "[a]\nnot_a_kv\n"},
		{"invalid_empty_key", "[a]\n= 1\n"},

		// Lists: quoting and comment splitting.
		{"list_with_hash_in_quotes", "[s]\nxs = 1, \"2#x\", 3\n"},
		{"list_with_inline_comment", "[s]\nxs = 1, 2, 3 # c\n"},
		{"list_with_spaces", "[s]\nxs = 1,  2 ,3\n"},
		{"list_with_quoted_spaces", "[s]\nxs = \" a \", ' b '\n"},

		// Triple-quoted single-line, with inline comment.
		{"triple_single_line", "[s]\nml = \"\"\"x\"\"\" # c\n"},

		// Interpolation: missing option and whitespace inside token.
		{"interpolation_missing_option", "[s]\na = %(missing)s\n"},
		{"interpolation_token_whitespace", "[s]\na = %( b )s\nb = ok\n"},
		{"default_section_inheritance", "[DEFAULT]\ncommon = /tmp\n[a]\npath = %(common)s/bin\n"},
		{"percent_literal", "[s]\nliteral = 100%%\n"},
		{"tab_indented_section", "\t[a]\n\tkey = value\n"},
		{"nested_default_section", "[DEFAULT]\nbase = /base\n[a]\nvalue = %(base)s\n[[a.child]]\nchild = %(value)s\n"},
		{"default_comments", "# before default\n[DEFAULT]\ndefault = ok\n[a]\nval = %(default)s\n# after\n"},
	}

	total := 0
	passed := 0

	for _, tc := range cases {
		total++
		py := runOracle(t, tc.in)

		goCfg, goErr := LoadReader(strings.NewReader(tc.in))
		var goTree map[string]any
		var goDumpErr error
		if goErr == nil && goCfg != nil {
			goTree, goDumpErr = dumpGoSectionInterpolated(goCfg, goCfg.root)
		}
		if !py.OK {
			// Python oracle errors include interpolation errors triggered by __getitem__ during dump_section.
			if goErr == nil && goDumpErr == nil {
				t.Logf("FAIL %s: python error %s, go ok", tc.name, py.Error.Type)
				continue
			}
			passed++
			continue
		}
		if goErr != nil || goDumpErr != nil {
			t.Logf("FAIL %s: python ok, go error: %v %v", tc.name, goErr, goDumpErr)
			continue
		}

		// Compare dumped trees (structure+values+comments).
		var pyAny any
		pyTreeBytes, _ := json.Marshal(py.Tree)
		_ = json.Unmarshal(pyTreeBytes, &pyAny)
		var goAny any
		goTreeBytes, _ := json.Marshal(goTree)
		_ = json.Unmarshal(goTreeBytes, &goAny)
		if !reflect.DeepEqual(pyAny, goAny) {
			t.Logf("FAIL %s: tree mismatch", tc.name)
			if tc.name == "smoke_basic" {
				t.Logf("PY: %s", string(pyTreeBytes))
				t.Logf("GO: %s", string(goTreeBytes))
			}
			continue
		}

		// Compare write() loosely by exact line list.
		var buf bytes.Buffer
		if err := goCfg.writeTo(&buf); err != nil {
			t.Logf("FAIL %s: go writeTo: %v", tc.name, err)
			continue
		}
		goOut := buf.String()
		pyOut := ""
		if len(py.Write) > 0 {
			pyOut = strings.Join(py.Write, "\n") + "\n"
		}
		if goOut != pyOut {
			t.Logf("FAIL %s: write mismatch", tc.name)
			if tc.name == "triple_quoted" {
				t.Logf("PY write joined: %q", pyOut)
				t.Logf("GO write joined: %q", goOut)
			}
			continue
		}

		passed++
	}

	percent := 0
	if total > 0 {
		percent = int(float64(passed) * 100 / float64(total))
	}
	t.Logf("PARITY SCORE: %d/%d (%d%%) cases matched oracle", passed, total, percent)
}

func TestConfigspecValidationParity_SimpleVal(t *testing.T) {
	cfgText := "[s]\na = 1\n[b]\nx = 2\n"
	specText := "[s]\na = any\n[b]\nmissing = any\n"

	py := runOracleWithSpec(t, cfgText, specText)
	if !py.OK {
		t.Fatalf("python oracle unexpected error: %v", py.Error)
	}

	goCfg, err := LoadReader(strings.NewReader(cfgText))
	if err != nil {
		t.Fatalf("go LoadReader: %v", err)
	}
	goSpec, err := LoadReader(strings.NewReader(specText))
	if err != nil {
		t.Fatalf("go spec LoadReader: %v", err)
	}
	goCfg.SetConfigspec(goSpec)
	res, err := goCfg.Validate(SimpleVal{})
	if err != nil {
		t.Fatalf("go Validate: %v", err)
	}

	// Compare JSON-normalized structures.
	pyResBytes, _ := json.Marshal(py.Validate)
	var pyAny any
	_ = json.Unmarshal(pyResBytes, &pyAny)

	goResBytes, _ := json.Marshal(res)
	var goAny any
	_ = json.Unmarshal(goResBytes, &goAny)

	if !reflect.DeepEqual(pyAny, goAny) {
		t.Fatalf("validate mismatch\npy=%s\ngo=%s", string(pyResBytes), string(goResBytes))
	}
}

func TestUnreprParity_Basic(t *testing.T) {
	cfgText := "[s]\nnum = 1\nflt = 1.5\nb1 = True\nb0 = False\nn = None\narr = [1, 2, 'x']\ntup = (1,)\nd = {'a': 1, 'b': 'x'}\n"
	py := runOracleUnrepr(t, cfgText)
	if !py.OK {
		t.Fatalf("python oracle error: %v", py.Error)
	}

	goCfg, err := LoadReaderWithOptions(strings.NewReader(cfgText), Options{Unrepr: ptrBool(true)})
	if err != nil {
		t.Fatalf("go LoadReaderWithOptions: %v", err)
	}

	sec := goCfg.Section("s")
	if got, ok := sec.GetAny("num"); !ok || got.(int64) != 1 {
		t.Fatalf("num=%v ok=%v", got, ok)
	}
	if got, ok := sec.GetAny("b1"); !ok || got.(bool) != true {
		t.Fatalf("b1=%v ok=%v", got, ok)
	}

	// Compare write() output in unrepr mode (uses repr()).
	var buf bytes.Buffer
	if err := goCfg.writeTo(&buf); err != nil {
		t.Fatalf("go writeTo: %v", err)
	}
	pyOut := ""
	if len(py.Write) > 0 {
		pyOut = strings.Join(py.Write, "\n") + "\n"
	}
	if buf.String() != pyOut {
		t.Fatalf("write mismatch\npy=%q\ngo=%q", pyOut, buf.String())
	}
}
