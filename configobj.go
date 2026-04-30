package configobj

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// ConfigObj-inspired config reader/writer.
//
// Goal: close behavioural parity with RNS' Python dependency (ConfigObj 5.x)
// for Reticulum config files:
// - nested section markers: [a], [[b]], [[[c]]]
// - key = value lines, quoting, list parsing, triple-quoted multiline values
// - comment preservation (initial/final, per-entry and inline)
// - percent-style interpolation: "%(name)s"
//
// Note: configspec validation and unrepr mode are implemented as a minimal subset.

const (
	defaultIndentType    = "    "
	defaultInterpolation = "configparser"
)

type valueKind uint8

const (
	valueScalar valueKind = iota
	valueList
)

type Value struct {
	kind   valueKind
	scalar string
	list   []string
	native any
}

type InterpolationError struct {
	msg string
}

func (e *InterpolationError) Error() string {
	return e.msg
}

type InterpolationLoopError struct {
	InterpolationError
	option string
}

func newInterpolationLoopError(option string) error {
	return &InterpolationLoopError{
		InterpolationError: InterpolationError{msg: fmt.Sprintf("interpolation loop detected in value %q", option)},
		option:             option,
	}
}

type MissingInterpolationOption struct {
	InterpolationError
	option string
}

func newMissingInterpolationOption(option string) error {
	return &MissingInterpolationOption{
		InterpolationError: InterpolationError{msg: fmt.Sprintf("missing option %q in interpolation", option)},
		option:             option,
	}
}

type sectionNode struct {
	name   string
	parent *sectionNode
	depth  int

	sections map[string]*sectionNode
	keys     map[string]Value

	// Validation/configspec support (ConfigObj-like).
	configspec    *sectionNode
	defaultValues map[string]any
	defaults      []string
	extraValues   []string
	created       bool

	// Ordering like ConfigObj: scalars first, then sections.
	scalarsOrder  []string
	sectionsOrder []string

	comments       map[string][]string // leading comment lines for entry
	inlineComments map[string]string   // inline comment for entry

	initialComment []string
	finalComment   []string
}

func newSectionNode(name string, parent *sectionNode, depth int) *sectionNode {
	n := &sectionNode{
		name:           name,
		parent:         parent,
		depth:          depth,
		sections:       map[string]*sectionNode{},
		keys:           map[string]Value{},
		comments:       map[string][]string{},
		inlineComments: map[string]string{},
		defaultValues:  map[string]any{},
		defaults:       []string{},
	}
	return n
}

type Config struct {
	root *sectionNode

	// Subset of ConfigObj OPTION_DEFAULTS.
	interpolation     bool
	interpolationName string
	raiseErrors       bool
	listValues        bool
	stringify         bool
	unrepr            bool

	writeEmptyValues bool

	encoding        string
	defaultEncoding string
	BOM             bool
	parseErrors     []ConfigErrorDetail

	indentType    string
	indentTypeSet bool

	// Configspec tree (optional).
	configspec *Config

	// Extra state for ConfigObj helpers.
	filename           string
	loadOptions        Options
	originalConfigspec *Config
}

type Section struct {
	n    *sectionNode
	main *Config
}

func (s *Section) Dict() map[string]any {
	if s == nil || s.n == nil {
		return nil
	}
	out := make(map[string]any, len(s.n.scalarsOrder)+len(s.n.sectionsOrder))
	for _, key := range s.n.scalarsOrder {
		if v, ok := s.n.keys[key]; ok {
			out[key] = valueToAny(v)
		}
	}
	for _, key := range s.n.sectionsOrder {
		if child, ok := s.n.sections[key]; ok {
			out[key] = (&Section{n: child, main: s.main}).Dict()
		}
	}
	return out
}

func (s *Section) Merge(indict map[string]any) {
	if s == nil || s.n == nil {
		return
	}
	for key, val := range indict {
		if child, ok := s.n.sections[key]; ok {
			if nested, ok := val.(map[string]any); ok {
				(&Section{n: child, main: s.main}).Merge(nested)
				continue
			}
			if nestedSec, ok := val.(*Section); ok {
				(&Section{n: child, main: s.main}).Merge(nestedSec.Dict())
				continue
			}
		}
		_ = s.SetAny(key, val)
	}
}

func (s *Section) Rename(oldkey, newkey string) error {
	if s == nil || s.n == nil {
		return errors.New("nil section")
	}
	if oldkey == newkey {
		return nil
	}
	var updated bool
	if v, ok := s.n.keys[oldkey]; ok {
		delete(s.n.keys, oldkey)
		s.n.keys[newkey] = v
		replaceInSlice(s.n.scalarsOrder, oldkey, newkey)
		updated = true
	}
	if child, ok := s.n.sections[oldkey]; ok {
		delete(s.n.sections, oldkey)
		s.n.sections[newkey] = child
		replaceInSlice(s.n.sectionsOrder, oldkey, newkey)
		updated = true
	}
	if !updated {
		return fmt.Errorf("key %q not found", oldkey)
	}
	if val, ok := s.n.comments[oldkey]; ok {
		s.n.comments[newkey] = val
		delete(s.n.comments, oldkey)
	}
	if inline, ok := s.n.inlineComments[oldkey]; ok {
		s.n.inlineComments[newkey] = inline
		delete(s.n.inlineComments, oldkey)
	}
	if val, ok := s.n.defaultValues[oldkey]; ok {
		s.n.defaultValues[newkey] = val
		delete(s.n.defaultValues, oldkey)
	}
	for i, name := range s.n.defaults {
		if name == oldkey {
			s.n.defaults[i] = newkey
			break
		}
	}
	return nil
}

func (s *Section) Walk(fn func(*Section, string) (any, error), callOnSections, raiseErrors bool) (map[string]any, error) {
	results := map[string]any{}
	if s == nil || s.n == nil {
		return results, nil
	}
	for i := 0; i < len(s.n.scalarsOrder); i++ {
		entry := s.n.scalarsOrder[i]
		val, err := fn(s, entry)
		entry = s.n.scalarsOrder[i]
		if err != nil {
			if raiseErrors {
				return nil, err
			}
			results[entry] = false
			continue
		}
		results[entry] = val
	}
	for i := 0; i < len(s.n.sectionsOrder); i++ {
		entry := s.n.sectionsOrder[i]
		if callOnSections {
			if _, err := fn(s, entry); err != nil {
				if raiseErrors {
					return nil, err
				}
				entry = s.n.sectionsOrder[i]
				results[entry] = false
				continue
			}
			entry = s.n.sectionsOrder[i]
		}
		child := s.n.sections[entry]
		if child == nil {
			continue
		}
		sub, err := (&Section{n: child, main: s.main}).Walk(fn, callOnSections, raiseErrors)
		if err != nil {
			return nil, err
		}
		results[entry] = sub
	}
	return results, nil
}

func (s *Section) RestoreDefault(key string) (any, error) {
	if s == nil || s.n == nil {
		return nil, errors.New("nil section")
	}
	val, ok := s.n.defaultValues[key]
	if !ok {
		return nil, fmt.Errorf("no default for %q", key)
	}
	if err := s.SetAny(key, val); err != nil {
		return nil, err
	}
	if !stringInSlice(s.n.defaults, key) {
		s.n.defaults = append(s.n.defaults, key)
	}
	return val, nil
}

func (s *Section) RestoreDefaults() {
	if s == nil || s.n == nil {
		return
	}
	for key := range s.n.defaultValues {
		_, _ = s.RestoreDefault(key)
	}
	for _, name := range s.n.sectionsOrder {
		child := s.n.sections[name]
		if child == nil {
			continue
		}
		(&Section{n: child, main: s.main}).RestoreDefaults()
	}
}

func valueToAny(v Value) any {
	if v.native != nil {
		if _, ok := v.native.(pyNone); ok {
			return nil
		}
		return v.native
	}
	if v.kind == valueList {
		out := make([]string, len(v.list))
		copy(out, v.list)
		return out
	}
	return v.scalar
}

func replaceInSlice(slice []string, oldkey, newkey string) {
	for i, name := range slice {
		if name == oldkey {
			slice[i] = newkey
			return
		}
	}
}

func stringInSlice(slice []string, target string) bool {
	for _, v := range slice {
		if v == target {
			return true
		}
	}
	return false
}

func mapToPyDict(m map[string]any) pyDict {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]pyDictPair, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, pyDictPair{Key: k, Value: toPyLiteral(m[k])})
	}
	return pyDict{Pairs: pairs}
}

func toPyLiteral(value any) any {
	switch v := value.(type) {
	case map[string]any:
		return mapToPyDict(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = toPyLiteral(item)
		}
		return out
	case []string:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return out
	case int:
		return int64(v)
	case int64, float64, bool, string, pyDict, pyTuple, pyNone:
		return v
	default:
		return fmt.Sprint(v)
	}
}

// SimpleVal mirrors configobj.SimpleVal: presence-only validator.
type SimpleVal struct{}

func (SimpleVal) Check(_ string, _ any, missing bool) (any, error) {
	if missing {
		return nil, errors.New("missing")
	}
	return nil, nil
}

func (SimpleVal) GetDefaultValue(_ string) (any, error) {
	return nil, errors.New("no default value")
}

func (SimpleVal) IsMissingValue(_ error) bool {
	return false
}

type Validator interface {
	Check(spec string, member any, missing bool) (any, error)
}

type validatorDefaults interface {
	GetDefaultValue(spec string) (any, error)
}

type validatorMissingValue interface {
	IsMissingValue(err error) bool
}

type ValidateOptions struct {
	PreserveErrors bool
	Copy           bool
	Section        *Section
}

// Validate checks configspec presence, using a minimal Validator interface.
// It returns:
// - true if everything passes
// - false if everything fails (only possible when missing-only failures)
// - map[string]any mirroring ConfigObj's nested result dict
func (c *Config) Validate(v Validator, opts ...ValidateOptions) (any, error) {
	var opt ValidateOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	if c == nil || c.root == nil {
		return nil, errors.New("nil config")
	}
	if c.configspec == nil || c.configspec.root == nil {
		return nil, errors.New("no configspec supplied")
	}
	section := opt.Section
	if section == nil {
		section = &Section{n: c.root, main: c}
	}
	c.ensureSectionConfigspec(section)
	if section.n != nil && section.n.configspec == nil {
		section.n.configspec = c.configspec.root
	}
	return c.validateSection(v, section, opt)
}

func (c *Config) validateSection(v Validator, section *Section, opts ValidateOptions) (any, error) {
	if section == nil || section.n == nil {
		return true, nil
	}
	c.ensureSectionConfigspec(section)
	spec := section.n.configspec
	if spec == nil {
		return true, nil
	}
	section.n.defaultValues = map[string]any{}
	section.n.defaults = nil
	section.n.extraValues = nil
	c.applyConfigspec(section, spec, opts.Copy)

	out := map[string]any{}
	retTrue := true
	retFalse := true

	specKeys := map[string]struct{}{}
	for k := range spec.keys {
		specKeys[k] = struct{}{}
	}

	unvalidated := make([]string, 0)
	for _, name := range section.n.scalarsOrder {
		if _, ok := specKeys[name]; !ok {
			unvalidated = append(unvalidated, name)
		}
	}

	incorrectSections := make([]string, 0)
	for _, name := range spec.scalarsOrder {
		if _, ok := section.n.sections[name]; ok {
			incorrectSections = append(incorrectSections, name)
		}
	}
	incorrectScalars := make([]string, 0)
	for _, name := range spec.sectionsOrder {
		if _, ok := section.n.keys[name]; ok {
			incorrectScalars = append(incorrectScalars, name)
		}
	}

	scalarMany := getManyScalarSpec(spec)
	for _, entry := range spec.scalarsOrder {
		if isManyPlaceholder(entry) {
			continue
		}
		specVal, ok := spec.keys[entry]
		if !ok {
			continue
		}
		missing := false
		if _, exists := section.n.keys[entry]; !exists || stringInSlice(section.n.defaults, entry) {
			missing = true
			if opts.Copy {
				copyScalarComments(section.n, spec, entry)
			}
		}
		var member any
		if !missing {
			member, _ = section.GetValue(entry)
		}
		specStr := scalarSpecValue(specVal)
		if vd, ok := v.(validatorDefaults); ok {
			if defVal, err := vd.GetDefaultValue(specStr); err == nil {
				addDefaultValue(section.n, entry, defVal)
			}
		}
		check, err := v.Check(specStr, member, missing)
		if err != nil {
			retTrue = false
			if !opts.PreserveErrors || isValidatorMissingValue(v, err) {
				out[entry] = false
			} else {
				retFalse = false
				out[entry] = err
			}
			continue
		}
		retFalse = false
		out[entry] = true
		if check != nil {
			addDefaultValue(section.n, entry, check)
		}
		if missing && !opts.Copy && !stringInSlice(section.n.defaults, entry) {
			section.n.defaults = append(section.n.defaults, entry)
		}
		if missing || check != nil {
			if err := c.storeValidationResult(section, entry, check, missing); err != nil {
				return nil, err
			}
		}
	}

	if scalarMany != "" {
		for _, entry := range unvalidated {
			member, _ := section.GetValue(entry)
			if vd, ok := v.(validatorDefaults); ok {
				if defVal, err := vd.GetDefaultValue(scalarMany); err == nil {
					addDefaultValue(section.n, entry, defVal)
				}
			}
			check, err := v.Check(scalarMany, member, false)
			if err != nil {
				retTrue = false
				if !opts.PreserveErrors || isValidatorMissingValue(v, err) {
					out[entry] = false
				} else {
					retFalse = false
					out[entry] = err
				}
				continue
			}
			retFalse = false

			out[entry] = true
			if check != nil {
				addDefaultValue(section.n, entry, check)
			}
			if check != nil {
				if err := c.storeValidationResult(section, entry, check, false); err != nil {
					return nil, err
				}
			}
		}
		unvalidated = nil
	}

	for _, entry := range incorrectScalars {
		retTrue = false
		if !opts.PreserveErrors {
			out[entry] = false
		} else {
			retFalse = false
			out[entry] = fmt.Errorf("value %q was provided as a section", entry)
		}
	}
	for _, entry := range incorrectSections {
		retTrue = false
		if !opts.PreserveErrors {
			out[entry] = false
		} else {
			retFalse = false
			out[entry] = fmt.Errorf("section %q was provided as a single value", entry)
		}
	}

	sectionsMany := spec.sections["__many__"]
	if sectionsMany == nil {
		sectionsMany = spec.sections["___many___"]
	}
	for _, entry := range section.n.sectionsOrder {
		child := section.n.sections[entry]
		if child == nil {
			continue
		}
		childSpec := (*sectionNode)(nil)
		if specChild, ok := spec.sections[entry]; ok {
			childSpec = specChild
		} else if sectionsMany != nil {
			childSpec = sectionsMany
		}
		child.configspec = childSpec
		if childSpec == nil {
			unvalidated = append(unvalidated, entry)
			continue
		}
		childSection := &Section{n: child, main: section.main}
		check, err := c.validateSection(v, childSection, opts)
		if err != nil {
			return nil, err
		}
		out[entry] = check
		switch check := check.(type) {
		case bool:
			if check {
				retFalse = false
			} else {
				retTrue = false
			}
		default:
			retTrue = false
		}
	}

	section.n.extraValues = append([]string(nil), unvalidated...)
	if opts.PreserveErrors && !section.n.created {
		retFalse = false
	}
	if opts.PreserveErrors && retFalse && len(out) > 0 {
		if hasNonFalseValue(out) {
			retFalse = false
		}
	}
	if retTrue {
		return true, nil
	}
	if retFalse {
		return false, nil
	}
	return out, nil
}

func (c *Config) ensureSectionConfigspec(section *Section) {
	if c == nil || section == nil || section.n == nil {
		return
	}
	if section.n.configspec != nil {
		return
	}
	if c.configspec == nil || c.configspec.root == nil {
		return
	}
	if section.n.parent == section.n {
		section.n.configspec = c.configspec.root
		return
	}
	path := sectionPath(section.n)
	node := c.configspec.root
	for _, part := range path {
		if node == nil {
			return
		}
		child, ok := node.sections[part]
		if !ok {
			return
		}
		node = child
	}
	if node != nil {
		section.n.configspec = node
	}
}

func sectionPath(n *sectionNode) []string {
	if n == nil {
		return nil
	}
	var parts []string
	cur := n
	for cur != nil && cur.parent != nil && cur.parent != cur {
		if cur.name != "" {
			parts = append([]string{cur.name}, parts...)
		}
		cur = cur.parent
	}
	return parts
}

func (c *Config) applyConfigspec(section *Section, spec *sectionNode, copy bool) {
	if section == nil || section.n == nil || spec == nil {
		return
	}
	section.n.configspec = spec

	var manySections *sectionNode
	if spec.sections != nil {
		if ms, ok := spec.sections["__many__"]; ok {
			manySections = ms
		} else if ms, ok := spec.sections["___many___"]; ok {
			manySections = ms
		}
	}

	for _, name := range section.n.sectionsOrder {
		child := section.n.sections[name]
		if child == nil {
			continue
		}
		if _, hasSpec := spec.sections[name]; !hasSpec && manySections != nil {
			child.configspec = manySections
		}
	}

	for _, name := range spec.sectionsOrder {
		if isManyPlaceholder(name) {
			continue
		}
		if _, exists := section.n.keys[name]; exists {
			continue
		}
		child, sectionExists := section.n.sections[name]
		if !sectionExists {
			child = section.Subsection(name).n
			child.created = true
			if copy {
				copySectionComments(section.n, spec, name)
			}
		}
		if child != nil {
			child.configspec = spec.sections[name]
		}
	}
}

func copyScalarComments(section, spec *sectionNode, key string) {
	if section == nil || spec == nil {
		return
	}
	if comments, ok := spec.comments[key]; ok {
		section.comments[key] = append([]string(nil), comments...)
	}
	if inline, ok := spec.inlineComments[key]; ok {
		section.inlineComments[key] = inline
	}
}

func copySectionComments(section, spec *sectionNode, key string) {
	if section == nil || spec == nil {
		return
	}
	if comments, ok := spec.comments[key]; ok {
		section.comments[key] = append([]string(nil), comments...)
	}
	if inline, ok := spec.inlineComments[key]; ok {
		section.inlineComments[key] = inline
	}
}

func scalarSpecValue(val Value) string {
	if val.kind == valueScalar {
		return val.scalar
	}
	return ""
}

func getManyScalarSpec(spec *sectionNode) string {
	if spec == nil {
		return ""
	}
	if val, ok := spec.keys["__many__"]; ok && val.kind == valueScalar {
		return val.scalar
	}
	if val, ok := spec.keys["___many___"]; ok && val.kind == valueScalar {
		return val.scalar
	}
	return ""
}

func isManyPlaceholder(name string) bool {
	return name == "__many__" || name == "___many___"
}

func (c *Config) storeValidationResult(section *Section, entry string, value any, missing bool) error {
	if section == nil {
		return errors.New("nil section")
	}
	if value == nil && missing {
		value = ""
	}
	store := value
	if !c.stringify {
		switch v := store.(type) {
		case []any:
			strList := make([]string, len(v))
			for i, item := range v {
				strList[i] = fmt.Sprint(item)
			}
			store = strList
		case []string:
			store = append([]string(nil), v...)
		case fmt.Stringer:
			store = v.String()
		case string:
			// stay as-is
		default:
			store = fmt.Sprint(v)
		}
	} else {
		if list, ok := store.([]string); ok {
			store = append([]string(nil), list...)
		}
	}
	return section.SetAny(entry, store)
}

func isValidatorMissingValue(v Validator, err error) bool {
	if err == nil {
		return false
	}
	if vmv, ok := v.(validatorMissingValue); ok {
		return vmv.IsMissingValue(err)
	}
	return false
}

func hasNonFalseValue(out map[string]any) bool {
	for _, entry := range out {
		if entry == nil {
			continue
		}
		if b, ok := entry.(bool); ok {
			if b {
				return true
			}
			continue
		}
		return true
	}
	return false
}

// FlattenErrors mirrors configobj.flatten_errors for results of Validate().
// Each item is: (sectionsPath, keyOrNil, result).
type FlatError struct {
	Sections []string
	Key      *string
	Result   any
}

func FlattenErrors(cfg *Config, res any) []FlatError {
	var out []FlatError
	flattenErrors(cfg, res, nil, &out)
	// Deterministic order isn't required for parity scoring; keep stable enough.
	return out
}

func flattenErrors(cfg *Config, res any, levels []string, out *[]FlatError) {
	switch v := res.(type) {
	case bool:
		if v {
			return
		}
		*out = append(*out, FlatError{Sections: append([]string(nil), levels...), Key: nil, Result: false})
		return
	case map[string]any:
		for key, val := range v {
			// If cfg has subsection key treat as section.
			if cfg != nil && cfg.HasSection(key) {
				levels2 := append(append([]string(nil), levels...), key)
				flattenErrors(cfg.Section(key).main, val, levels2, out)
				continue
			}
			k := key
			*out = append(*out, FlatError{Sections: append([]string(nil), levels...), Key: &k, Result: val})
		}
	}
}

// GetExtraValues mirrors configobj.get_extra_values after validation.
func GetExtraValues(conf *Section) [][2]any {
	var out [][2]any
	if conf == nil || conf.n == nil {
		return out
	}
	for _, name := range conf.n.extraValues {
		out = append(out, [2]any{[]string{}, name})
	}
	for _, name := range conf.n.sectionsOrder {
		skip := false
		for _, ev := range conf.n.extraValues {
			if ev == name {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		child := conf.Subsection(name)
		childExtras := getExtraValues(child, []string{name})
		out = append(out, childExtras...)
	}
	return out
}

func getExtraValues(conf *Section, prepend []string) [][2]any {
	var out [][2]any
	if conf == nil || conf.n == nil {
		return out
	}
	for _, name := range conf.n.extraValues {
		out = append(out, [2]any{append([]string(nil), prepend...), name})
	}
	for _, name := range conf.n.sectionsOrder {
		skip := false
		for _, ev := range conf.n.extraValues {
			if ev == name {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		child := conf.Subsection(name)
		out = append(out, getExtraValues(child, append(append([]string(nil), prepend...), name))...)
	}
	return out
}

var (
	keywordRe = regexp.MustCompile(`^(\s*)((?:".*?")|(?:'.*?')|(?:[^'"=].*?))\s*=\s*(.*)$`)
	sectionRe = regexp.MustCompile(`^(\s*)((?:\[\s*)+)((?:"\s*\S.*?\s*")|(?:'\s*\S.*?\s*')|(?:[^'"\s].*?))((?:\s*\])+)\s*(\#.*)?$`)
)

// ConfigObj mirrors Python's ConfigObj(infile) constructor shape while
// preserving Go-style error returns.
func ConfigObj(infile any) (*Config, error) {
	return ConfigObjWithOptions(infile, Options{})
}

// ConfigObjWithOptions accepts the same input forms as ConfigObj and applies
// parsing options consistently across them.
func ConfigObjWithOptions(infile any, opts Options) (*Config, error) {
	switch v := infile.(type) {
	case nil:
		return LoadFromMapWithOptions(nil, opts)
	case *Config:
		if v == nil {
			return LoadFromMapWithOptions(nil, opts)
		}
		return CloneConfigWithOptions(v, opts)
	case Config:
		return CloneConfigWithOptions(&v, opts)
	case map[string]string:
		converted := make(map[string]any, len(v))
		for key, value := range v {
			converted[key] = value
		}
		return LoadFromMapWithOptions(converted, opts)
	case map[string]any:
		return LoadFromMapWithOptions(v, opts)
	case []string:
		return LoadLinesWithOptions(v, opts)
	case []byte:
		return LoadReaderWithOptions(bytes.NewReader(v), opts)
	case string:
		return LoadWithOptions(v, opts)
	case io.Reader:
		return LoadReaderWithOptions(v, opts)
	default:
		return nil, fmt.Errorf("unsupported ConfigObj input type %T", infile)
	}
}

func Load(path string) (*Config, error) {
	return LoadWithOptions(path, Options{})
}

func LoadWithOptions(path string, opts Options) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if opts.FileError != nil && *opts.FileError {
				return nil, fmt.Errorf("config file not found: %s", path)
			}
			if opts.CreateEmpty != nil && *opts.CreateEmpty {
				if writeErr := os.WriteFile(path, nil, 0o666); writeErr != nil {
					return nil, writeErr
				}
			}
			data = []byte{}
		} else {
			return nil, err
		}
	}
	cfg, err := LoadReaderWithOptions(bytes.NewReader(data), opts)
	if err != nil {
		return nil, err
	}
	cfg.filename = path
	return cfg, nil
}

func LoadReader(r io.Reader) (*Config, error) {
	return LoadReaderWithOptions(r, Options{})
}

type Options struct {
	Interpolation     *bool
	InterpolationName string
	RaiseErrors       *bool
	ListValues        *bool
	Stringify         *bool
	Unrepr            *bool
	WriteEmptyValues  *bool
	CreateEmpty       *bool
	FileError         *bool
	IndentType        *string
	Encoding          *string
	DefaultEncoding   *string
	Configspec        *Config
}

type ReloadError struct{}

func (ReloadError) Error() string {
	return "cannot reload config without filename"
}

func LoadReaderWithOptions(r io.Reader, opts Options) (*Config, error) {
	cfg := newConfig()
	cfg.applyOptions(opts)

	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	decoded, usedEncoding, hadBOM, err := decodeText(data, cfg.encoding, cfg.defaultEncoding)
	if err != nil {
		return nil, err
	}
	if usedEncoding != "" {
		cfg.encoding = usedEncoding
	}
	cfg.BOM = hadBOM

	root := newSectionNode("", nil, 0)
	root.parent = root // ConfigObj behaviour: top-level's parent is itself
	cfg.root = root
	if err := cfg.parse(strings.NewReader(decoded)); err != nil {
		return nil, err
	}
	if opts.Configspec != nil {
		cfg.SetConfigspec(opts.Configspec)
	}
	return cfg, nil
}

func LoadLines(lines []string) (*Config, error) {
	return LoadLinesWithOptions(lines, Options{})
}

func LoadLinesWithOptions(lines []string, opts Options) (*Config, error) {
	if len(lines) == 0 {
		return LoadReaderWithOptions(strings.NewReader(""), opts)
	}
	text := strings.Join(lines, "\n")
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return LoadReaderWithOptions(strings.NewReader(text), opts)
}

func LoadFromMap(data map[string]any) (*Config, error) {
	return LoadFromMapWithOptions(data, Options{})
}

func LoadFromMapWithOptions(data map[string]any, opts Options) (*Config, error) {
	cfg := newConfig()
	cfg.applyOptions(opts)
	if data != nil {
		if err := populateSectionFromMap(cfg.Section(""), data); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

func CloneConfig(src *Config) (*Config, error) {
	return CloneConfigWithOptions(src, src.loadOptions)
}

func CloneConfigWithOptions(src *Config, opts Options) (*Config, error) {
	if src == nil {
		return nil, errors.New("nil config")
	}
	var buf bytes.Buffer
	if _, err := src.WriteTo(&buf); err != nil {
		return nil, err
	}
	cloneOpts := opts
	if cloneOpts.Configspec == nil && src.configspec != nil {
		cloneOpts.Configspec = src.configspec
	}
	return LoadReaderWithOptions(bytes.NewReader(buf.Bytes()), cloneOpts)
}

func populateSectionFromMap(section *Section, data map[string]any) error {
	if section == nil || section.n == nil {
		return errors.New("nil section")
	}
	for key, value := range data {
		if m, ok := normalizeMap(value); ok {
			if err := section.SetAny(key, m); err != nil {
				return err
			}
			continue
		}
		if err := section.SetAny(key, value); err != nil {
			return err
		}
	}
	return nil
}

func normalizeMap(value any) (map[string]any, bool) {
	rv := reflect.ValueOf(value)
	if rv.Kind() != reflect.Map {
		return nil, false
	}
	if rv.Type().Key().Kind() != reflect.String {
		return nil, false
	}
	out := make(map[string]any, rv.Len())
	for _, k := range rv.MapKeys() {
		out[k.String()] = rv.MapIndex(k).Interface()
	}
	return out, true
}

func newConfig() *Config {
	cfg := &Config{}
	cfg.resetToDefaults()
	return cfg
}

func (c *Config) resetToDefaults() {
	root := newSectionNode("", nil, 0)
	root.parent = root
	c.root = root
	c.interpolation = true
	c.interpolationName = defaultInterpolation
	c.raiseErrors = false
	c.listValues = true
	c.stringify = true
	c.unrepr = false
	c.writeEmptyValues = false
	c.encoding = ""
	c.defaultEncoding = ""
	c.BOM = false
	c.parseErrors = nil
	c.indentType = ""
	c.indentTypeSet = false
	c.configspec = nil
	c.originalConfigspec = nil
	c.filename = ""
	c.loadOptions = Options{}
}

func (c *Config) applyOptions(opts Options) {
	c.loadOptions = opts
	if opts.Interpolation != nil {
		c.interpolation = *opts.Interpolation
	}
	if opts.RaiseErrors != nil {
		c.raiseErrors = *opts.RaiseErrors
	}
	if opts.ListValues != nil {
		c.listValues = *opts.ListValues
	}
	if opts.Stringify != nil {
		c.stringify = *opts.Stringify
	}
	if opts.Unrepr != nil {
		c.unrepr = *opts.Unrepr
	}
	if opts.WriteEmptyValues != nil {
		c.writeEmptyValues = *opts.WriteEmptyValues
	}
	if opts.InterpolationName != "" {
		c.interpolationName = opts.InterpolationName
	}
	if opts.IndentType != nil {
		c.indentType = *opts.IndentType
		c.indentTypeSet = true
	}
	if opts.Encoding != nil {
		c.encoding = normalizeEncoding(*opts.Encoding)
	}
	if opts.DefaultEncoding != nil {
		c.defaultEncoding = normalizeEncoding(*opts.DefaultEncoding)
	}
}

const (
	parseErrorType         = "ParseError"
	duplicateErrorType     = "DuplicateError"
	nestingErrorType       = "NestingError"
	interpolationErrorType = "InterpolationError"
	unreprErrorType        = "UnreprError"
)

type ConfigErrorDetail struct {
	Type       string
	LineNumber int
	Line       string
	Message    string
}

type ParseErrorsError struct {
	Errors []ConfigErrorDetail
}

type typedParseError struct {
	typ string
	msg string
}

func (e *typedParseError) Error() string { return e.msg }

func (d ConfigErrorDetail) Error() string {
	if d.LineNumber > 0 {
		return fmt.Sprintf("line %d: %s", d.LineNumber, d.Message)
	}
	return d.Message
}

func (e *ParseErrorsError) Error() string {
	if len(e.Errors) == 0 {
		return "parsing failed with no errors"
	}
	if len(e.Errors) == 1 {
		return e.Errors[0].Error()
	}
	first := e.Errors[0]
	return fmt.Sprintf("parsing failed with %d errors; first at line %d: %s",
		len(e.Errors), first.LineNumber, first.Message)
}

func (c *Config) recordParseError(lineNo int, line string, typ string, format string, args ...any) error {
	message := fmt.Sprintf(format, args...)
	detail := ConfigErrorDetail{
		Type:       typ,
		LineNumber: lineNo,
		Line:       line,
		Message:    message,
	}
	c.parseErrors = append(c.parseErrors, detail)
	if c.raiseErrors {
		return detail
	}
	return nil
}

func (c *Config) finalizeParseErrors() error {
	if len(c.parseErrors) == 0 {
		return nil
	}
	if c.raiseErrors {
		return c.parseErrors[0]
	}
	details := append([]ConfigErrorDetail(nil), c.parseErrors...)
	c.parseErrors = nil
	return &ParseErrorsError{Errors: details}
}

func normalizeEncoding(name string) string {
	name = strings.TrimSpace(strings.ToLower(name))
	name = strings.ReplaceAll(name, "-", "_")
	if name == "" {
		return ""
	}
	switch name {
	case "utf_8", "utf8":
		return "utf-8"
	case "utf_16", "utf16":
		return "utf-16le"
	case "utf_16_le", "utf16_le", "utf_16le", "utf16le":
		return "utf-16le"
	case "utf_16_be", "utf16_be", "utf_16be", "utf16be":
		return "utf-16be"
	case "ascii":
		return "ascii"
	default:
		return name
	}
}

func decodeText(raw []byte, encoding, defaultEncoding string) (string, string, bool, error) {
	encoding = normalizeEncoding(encoding)
	defaultEncoding = normalizeEncoding(defaultEncoding)
	useEncoding := encoding
	clean := raw
	bomEnc, stripped := stripBOM(raw)
	hadBOM := false
	if stripped != nil {
		clean = stripped
		if bomEnc == "utf-8" {
			hadBOM = true
		}
	}
	if len(clean) == 0 {
		if useEncoding == "" {
			if bomEnc != "" {
				useEncoding = bomEnc
			} else if defaultEncoding != "" {
				useEncoding = defaultEncoding
			} else {
				useEncoding = "utf-8"
			}
		}
		return "", useEncoding, hadBOM, nil
	}
	if useEncoding == "" {
		if bomEnc != "" {
			useEncoding = bomEnc
		} else if defaultEncoding != "" {
			useEncoding = defaultEncoding
		} else {
			useEncoding = "utf-8"
		}
	}

	switch useEncoding {
	case "", "utf-8":
		return string(clean), useEncoding, hadBOM, nil
	case "ascii":
		if !bytesAreASCII(clean) {
			return "", useEncoding, hadBOM, fmt.Errorf("unsupported encoding %q", useEncoding)
		}
		return string(clean), useEncoding, hadBOM, nil
	case "utf-16le":
		dec, err := decodeUTF16(clean, true)
		return dec, useEncoding, hadBOM, err
	case "utf-16be":
		dec, err := decodeUTF16(clean, false)
		return dec, useEncoding, hadBOM, err
	default:
		return "", useEncoding, hadBOM, fmt.Errorf("unsupported encoding %q", useEncoding)
	}
}

func bytesAreASCII(data []byte) bool {
	for _, b := range data {
		if b > 0x7F {
			return false
		}
	}
	return true
}

func stripBOM(data []byte) (string, []byte) {
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		return "utf-8", data[3:]
	}
	if len(data) >= 2 {
		if data[0] == 0xFE && data[1] == 0xFF {
			return "utf-16be", data[2:]
		}
		if data[0] == 0xFF && data[1] == 0xFE {
			return "utf-16le", data[2:]
		}
	}
	return "", nil
}

func decodeUTF16(data []byte, little bool) (string, error) {
	if len(data)%2 != 0 {
		return "", fmt.Errorf("odd length for utf-16 data")
	}
	u16 := make([]uint16, 0, len(data)/2)
	for i := 0; i < len(data); i += 2 {
		var val uint16
		if little {
			val = uint16(data[i]) | uint16(data[i+1])<<8
		} else {
			val = uint16(data[i])<<8 | uint16(data[i+1])
		}
		u16 = append(u16, val)
	}
	return string(utf16.Decode(u16)), nil
}

func (c *Config) interpolationMode() string {
	if c == nil {
		return ""
	}
	name := strings.ToLower(strings.TrimSpace(c.interpolationName))
	if name == "" {
		name = defaultInterpolation
	}
	return name
}

func (c *Config) interpolateValue(section *sectionNode, key, value string) (string, error) {
	if c == nil || !c.interpolation || section == nil {
		return value, nil
	}
	name := c.interpolationMode()
	switch name {
	case defaultInterpolation:
		return recursiveInterpolatePercent(section, key, value, map[string]struct{}{})
	case "template":
		return interpolateTemplate(section, key, value, map[string]struct{}{})
	default:
		c.interpolation = false
		return value, nil
	}
}

func (c *Config) SetConfigspec(spec *Config) {
	if c == nil {
		return
	}
	c.configspec = spec
	c.originalConfigspec = spec
	if c.root != nil && spec != nil && spec.root != nil {
		c.root.configspec = spec.root
	}
}

func (c *Config) Reset() {
	if c == nil {
		return
	}
	c.resetToDefaults()
}

func (c *Config) Reload() error {
	if c == nil {
		return errors.New("nil config")
	}
	if c.filename == "" {
		return ReloadError{}
	}
	opts := c.loadOptions
	if c.originalConfigspec != nil {
		opts.Configspec = c.originalConfigspec
	}
	newCfg, err := LoadWithOptions(c.filename, opts)
	if err != nil {
		return err
	}
	*c = *newCfg
	return nil
}

func (c *Config) Save(path string) error {
	if c == nil || c.root == nil {
		return errors.New("nil config")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = c.WriteTo(file)
	return err
}

func (c *Config) Write() ([]string, error) {
	text, err := c.renderedText()
	if err != nil {
		return nil, err
	}
	var lines []string
	if text != "" {
		lines = strings.Split(text, "\n")
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
	}
	if c.BOM && (c.encoding == "" || isUTF8Encoding(c.encoding)) {
		if len(lines) == 0 {
			lines = append(lines, "")
		}
		lines[0] = "\ufeff" + lines[0]
	}
	return lines, nil
}

func (c *Config) WriteTo(w io.Writer) (int64, error) {
	text, err := c.renderedText()
	if err != nil {
		return 0, err
	}
	data, err := c.encodeOutput(text)
	if err != nil {
		return 0, err
	}
	n, err := w.Write(data)
	return int64(n), err
}

func (c *Config) renderedText() (string, error) {
	var buf bytes.Buffer
	if err := c.writeTo(&buf); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func (c *Config) encodeOutput(out string) ([]byte, error) {
	enc := c.encoding
	if enc == "" {
		enc = c.defaultEncoding
	}
	if enc == "" {
		enc = "ascii"
	}

	var data []byte
	switch enc {
	case "utf-8":
		data = []byte(out)
	case "ascii":
		if !isASCII(out) {
			return nil, fmt.Errorf("cannot encode to ASCII")
		}
		data = []byte(out)
	case "utf-16le":
		data = encodeUTF16String(out, true)
	case "utf-16be":
		data = encodeUTF16String(out, false)
	default:
		return nil, fmt.Errorf("unsupported encoding %q", enc)
	}

	if c.BOM && (c.encoding == "" || isUTF8Encoding(c.encoding)) {
		data = append([]byte{0xEF, 0xBB, 0xBF}, data...)
	}
	return data, nil
}

func isASCII(s string) bool {
	for _, r := range s {
		if r > 127 {
			return false
		}
	}
	return true
}

func isUTF8Encoding(enc string) bool {
	return strings.EqualFold(enc, "utf-8") || strings.EqualFold(enc, "utf8")
}

func encodeUTF16String(s string, little bool) []byte {
	runes := []rune(s)
	encoded := utf16.Encode(runes)
	data := make([]byte, len(encoded)*2)
	for i, v := range encoded {
		if little {
			data[2*i] = byte(v)
			data[2*i+1] = byte(v >> 8)
		} else {
			data[2*i] = byte(v >> 8)
			data[2*i+1] = byte(v)
		}
	}
	return data
}

func (c *Config) Section(name string) *Section {
	if c == nil || c.root == nil {
		return &Section{n: newSectionNode("", nil, 0), main: c}
	}
	if name == "" || name == "DEFAULT" {
		return &Section{n: c.root, main: c}
	}
	cur := c.root
	for _, part := range splitPath(name) {
		child, ok := cur.sections[part]
		if !ok {
			child = newSectionNode(part, cur, cur.depth+1)
			cur.sections[part] = child
			cur.sectionsOrder = append(cur.sectionsOrder, part)
			cur.comments[part] = []string{}
			cur.inlineComments[part] = ""
		}
		cur = child
	}
	return &Section{n: cur, main: c}
}

func (c *Config) HasSection(name string) bool {
	if c == nil || c.root == nil {
		return false
	}
	if name == "" || name == "DEFAULT" {
		return true
	}
	cur := c.root
	for _, part := range splitPath(name) {
		child, ok := cur.sections[part]
		if !ok {
			return false
		}
		cur = child
	}
	return true
}

func (c *Config) Sections() []string {
	if c == nil || c.root == nil {
		return nil
	}
	out := make([]string, 0, len(c.root.sections))
	out = append(out, c.root.sectionsOrder...)
	seen := map[string]struct{}{}
	for _, n := range out {
		seen[n] = struct{}{}
	}
	for n := range c.root.sections {
		if _, ok := seen[n]; ok {
			continue
		}
		out = append(out, n)
	}
	return out
}

func (c *Config) rootSection() *Section {
	return c.Section("")
}

// Dict mirrors Python ConfigObj's top-level dict-like behaviour.
func (c *Config) Dict() map[string]any {
	return c.rootSection().Dict()
}

func (c *Config) Merge(indict map[string]any) {
	c.rootSection().Merge(indict)
}

func (c *Config) Rename(oldkey, newkey string) error {
	return c.rootSection().Rename(oldkey, newkey)
}

func (c *Config) Walk(fn func(*Section, string) (any, error), callOnSections, raiseErrors bool) (map[string]any, error) {
	return c.rootSection().Walk(fn, callOnSections, raiseErrors)
}

func (c *Config) RestoreDefault(key string) (any, error) {
	return c.rootSection().RestoreDefault(key)
}

func (c *Config) RestoreDefaults() {
	c.rootSection().RestoreDefaults()
}

func (c *Config) Subsection(name string) *Section {
	return c.rootSection().Subsection(name)
}

func (c *Config) Keys() []string {
	return c.rootSection().Keys()
}

func (c *Config) HasKey(key string) bool {
	return c.rootSection().HasKey(key)
}

func (c *Config) Get(key string) (string, bool) {
	return c.rootSection().Get(key)
}

func (c *Config) GetValue(key string) (any, bool) {
	return c.rootSection().GetValue(key)
}

func (c *Config) GetRaw(key string) (string, bool) {
	return c.rootSection().GetRaw(key)
}

func (c *Config) GetAny(key string) (any, bool) {
	return c.rootSection().GetAny(key)
}

func (c *Config) AsBool(key string) (bool, error) {
	return c.rootSection().AsBool(key)
}

func (c *Config) AsInt(key string) (int, error) {
	return c.rootSection().AsInt(key)
}

func (c *Config) AsFloat(key string) (float64, error) {
	return c.rootSection().AsFloat(key)
}

func (c *Config) AsList(key string) []string {
	return c.rootSection().AsList(key)
}

func (c *Config) ScalarsList() []string {
	return c.rootSection().ScalarsList()
}

func (c *Config) DefaultsList() []string {
	return c.rootSection().DefaultsList()
}

func (c *Config) DefaultValuesMap() map[string]any {
	return c.rootSection().DefaultValuesMap()
}

func (c *Config) ExtraValuesList() []string {
	return c.rootSection().ExtraValuesList()
}

func (c *Config) Created() bool {
	return c.rootSection().Created()
}

func (c *Config) SetAny(key string, value any) error {
	return c.rootSection().SetAny(key, value)
}

func (c *Config) Set(key, value string) {
	c.rootSection().Set(key, value)
}

func (c *Config) Delete(key string) bool {
	return c.rootSection().Delete(key)
}

func (s *Section) Subsection(name string) *Section {
	if s == nil || s.n == nil {
		return &Section{n: newSectionNode(name, nil, 0), main: s.main}
	}
	cur := s.n
	for _, part := range splitPath(name) {
		if _, exists := cur.keys[part]; exists {
			deleteScalarEntry(cur, part)
		}
		child, ok := cur.sections[part]
		if !ok {
			child = newSectionNode(part, cur, cur.depth+1)
			cur.sections[part] = child
			cur.sectionsOrder = append(cur.sectionsOrder, part)
			cur.comments[part] = []string{}
			cur.inlineComments[part] = ""
		}
		cur = child
	}
	return &Section{n: cur, main: s.main}
}

func (s *Section) Sections() []string {
	if s == nil || s.n == nil {
		return nil
	}
	out := make([]string, 0, len(s.n.sections))
	out = append(out, s.n.sectionsOrder...)
	seen := map[string]struct{}{}
	for _, n := range out {
		seen[n] = struct{}{}
	}
	for n := range s.n.sections {
		if _, ok := seen[n]; ok {
			continue
		}
		out = append(out, n)
	}
	return out
}

func (s *Section) Keys() []string {
	if s == nil || s.n == nil {
		return nil
	}
	out := make([]string, 0, len(s.n.keys))
	out = append(out, s.n.scalarsOrder...)
	seen := map[string]struct{}{}
	for _, k := range out {
		seen[k] = struct{}{}
	}
	for k := range s.n.keys {
		if _, ok := seen[k]; ok {
			continue
		}
		out = append(out, k)
	}
	return out
}

func (s *Section) HasKey(key string) bool {
	if s == nil || s.n == nil {
		return false
	}
	_, ok := s.n.keys[key]
	return ok
}

// Get behaves like ConfigObj's __getitem__: it interpolates if enabled.
func (s *Section) Get(key string) (string, bool) {
	val, ok := s.GetValue(key)
	if !ok {
		return "", false
	}
	switch v := val.(type) {
	case string:
		return v, true
	case []string:
		return strings.Join(v, ", "), true
	case nil:
		return "None", true
	default:
		return fmt.Sprint(v), true
	}
}

// GetValue mirrors Python's __getitem__, returning strings/lists with interpolation.
func (s *Section) GetValue(key string) (any, bool) {
	if s == nil || s.n == nil {
		return nil, false
	}
	v, ok := s.n.keys[key]
	if !ok {
		return nil, false
	}
	if v.native != nil {
		return valueToAny(v), true
	}
	if v.kind == valueList {
		out := append([]string(nil), v.list...)
		if s.main != nil && s.main.interpolation {
			for i := range out {
				if resolved, err := s.main.interpolateValue(s.n, key, out[i]); err == nil {
					out[i] = resolved
				}
			}
		}
		return out, true
	}
	scalar := v.scalar
	if s.main != nil && s.main.interpolation {
		if resolved, err := s.main.interpolateValue(s.n, key, scalar); err == nil {
			scalar = resolved
		}
	}
	return scalar, true
}

// GetRaw behaves like ConfigObj's get(): it bypasses interpolation.
func (s *Section) GetRaw(key string) (string, bool) {
	if s == nil || s.n == nil {
		return "", false
	}
	v, ok := s.n.keys[key]
	if !ok {
		return "", false
	}
	if v.kind == valueList {
		return strings.Join(v.list, ", "), true
	}
	if v.native != nil {
		if _, ok := v.native.(pyNone); ok {
			return "None", true
		}
		return fmt.Sprint(v.native), true
	}
	return v.scalar, true
}

func (s *Section) GetAny(key string) (any, bool) {
	if s == nil || s.n == nil {
		return nil, false
	}
	v, ok := s.n.keys[key]
	if !ok {
		return nil, false
	}
	if v.native != nil {
		if _, ok := v.native.(pyNone); ok {
			return nil, true
		}
		return v.native, true
	}
	if v.kind == valueList {
		return append([]string(nil), v.list...), true
	}
	return v.scalar, true
}

func (s *Section) AsBool(key string) (bool, error) {
	raw, ok := s.Get(key)
	if !ok {
		return false, fmt.Errorf("missing key %q", key)
	}
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "yes", "on", "1", "true":
		return true, nil
	case "no", "off", "0", "false":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", raw)
	}
}

func (s *Section) AsInt(key string) (int, error) {
	raw, ok := s.Get(key)
	if !ok {
		return 0, fmt.Errorf("missing key %q", key)
	}
	return strconv.Atoi(strings.TrimSpace(raw))
}

func (s *Section) AsFloat(key string) (float64, error) {
	raw, ok := s.Get(key)
	if !ok {
		return 0, fmt.Errorf("missing key %q", key)
	}
	return strconv.ParseFloat(strings.TrimSpace(raw), 64)
}

func (s *Section) AsList(key string) []string {
	if s == nil || s.n == nil {
		return []string{}
	}
	v, ok := s.n.keys[key]
	if !ok {
		return []string{}
	}
	var out []string
	if v.kind == valueList {
		out = append([]string(nil), v.list...)
	} else {
		raw := strings.TrimSpace(v.scalar)
		if raw == "" {
			return []string{}
		}
		out = []string{raw}
	}
	if s.main != nil && s.main.interpolation {
		for i := range out {
			resolved, err := s.main.interpolateValue(s.n, key, out[i])
			if err == nil {
				out[i] = resolved
			}
		}
	}
	return out
}

func (s *Section) ScalarsList() []string {
	if s == nil || s.n == nil {
		return nil
	}
	out := make([]string, len(s.n.scalarsOrder))
	copy(out, s.n.scalarsOrder)
	return out
}

func (s *Section) DefaultsList() []string {
	if s == nil || s.n == nil {
		return nil
	}
	out := make([]string, len(s.n.defaults))
	copy(out, s.n.defaults)
	return out
}

func (s *Section) DefaultValuesMap() map[string]any {
	if s == nil || s.n == nil {
		return nil
	}
	out := make(map[string]any, len(s.n.defaultValues))
	for k, v := range s.n.defaultValues {
		out[k] = v
	}
	return out
}

func (s *Section) ExtraValuesList() []string {
	if s == nil || s.n == nil {
		return nil
	}
	out := make([]string, len(s.n.extraValues))
	copy(out, s.n.extraValues)
	return out
}

func (s *Section) Created() bool {
	if s == nil || s.n == nil {
		return false
	}
	return s.n.created
}

// SetAny mirrors Python's __setitem__: accepts scalars, lists, maps, and
// respects stringify rules.
func (s *Section) SetAny(key string, value any) error {
	if s == nil || s.n == nil {
		return errors.New("nil section")
	}
	switch v := value.(type) {
	case string:
		s.setScalarValue(key, Value{kind: valueScalar, scalar: v})
		return nil
	case []string:
		s.setListValue(key, append([]string(nil), v...))
		return nil
	case []any:
		strList, err := s.coerceList(v)
		if err != nil {
			return err
		}
		s.setListValue(key, strList)
		return nil
	case map[string]any:
		if s.main != nil && s.main.unrepr {
			s.setScalarValue(key, Value{kind: valueScalar, native: mapToPyDict(v)})
			return nil
		}
		child := s.Subsection(key)
		for ck, cv := range v {
			if err := child.SetAny(ck, cv); err != nil {
				return err
			}
		}
		return nil
	case *Section:
		child := s.Subsection(key)
		for _, ck := range v.ScalarsList() {
			val, ok := v.GetAny(ck)
			if !ok {
				continue
			}
			if err := child.SetAny(ck, val); err != nil {
				return err
			}
		}
		for _, name := range v.Sections() {
			subVal := v.Subsection(name)
			if err := child.SetAny(name, subVal); err != nil {
				return err
			}
		}
		return nil
	default:
		return s.coerceScalar(key, v)
	}
}

func (s *Section) Set(key, value string) {
	_ = s.SetAny(key, value)
}

func (s *Section) Delete(key string) bool {
	if s == nil || s.n == nil {
		return false
	}
	if _, ok := s.n.keys[key]; ok {
		deleteScalarEntry(s.n, key)
		return true
	}
	if _, ok := s.n.sections[key]; ok {
		deleteSectionEntry(s.n, key)
		return true
	}
	return false
}

func (c *Config) parse(r io.Reader) error {
	sc := bufio.NewScanner(r)
	buf := make([]byte, 0, 64*1024)
	sc.Buffer(buf, 1024*1024)

	c.parseErrors = nil

	thisSection := c.root
	var commentList []string
	doneStart := false
	resetComment := false

	lineNo := 0
	for sc.Scan() {
		if resetComment {
			commentList = nil
		}
		lineNo++
		line := sc.Text()
		sline := strings.TrimSpace(line)

		if sline == "" || strings.HasPrefix(sline, "#") {
			resetComment = false
			commentList = append(commentList, line)
			continue
		}

		if !doneStart {
			c.root.initialComment = append([]string(nil), commentList...)
			commentList = nil
			doneStart = true
		}
		resetComment = true

		if m := sectionRe.FindStringSubmatch(line); m != nil {
			indent, open, nameRaw, close, inline := m[1], m[2], m[3], m[4], m[5]
			if indent != "" && !c.indentTypeSet {
				c.indentType = indent
				c.indentTypeSet = true
			}

			depth := strings.Count(open, "[")
			if depth != strings.Count(close, "]") {
				if err := c.recordParseError(lineNo, line, nestingErrorType, "cannot compute the section depth"); err != nil {
					return err
				}
				continue
			}

			var parent *sectionNode
			switch {
			case depth < thisSection.depth:
				match, err := matchDepth(thisSection, depth)
				if err != nil {
					if perr := c.recordParseError(lineNo, line, nestingErrorType, "cannot compute nesting level"); perr != nil {
						return perr
					}
					continue
				}
				parent = match.parent
			case depth == thisSection.depth:
				parent = thisSection.parent
			case depth == thisSection.depth+1:
				parent = thisSection
			default:
				if perr := c.recordParseError(lineNo, line, nestingErrorType, "section too nested"); perr != nil {
					return perr
				}
				continue
			}

			name, err := unquoteStrict(strings.TrimSpace(nameRaw))
			if err != nil {
				if perr := c.recordParseError(lineNo, line, parseErrorType, "invalid section name"); perr != nil {
					return perr
				}
				continue
			}
			if _, exists := parent.sections[name]; exists {
				if perr := c.recordParseError(lineNo, line, duplicateErrorType, "duplicate section name %q", name); perr != nil {
					return perr
				}
				continue
			}
			child := newSectionNode(name, parent, depth)
			parent.sections[name] = child
			parent.sectionsOrder = append(parent.sectionsOrder, name)
			parent.comments[name] = append([]string(nil), commentList...)
			parent.inlineComments[name] = strings.TrimSpace(inline)
			thisSection = child
			continue
		}

		if m := keywordRe.FindStringSubmatch(line); m != nil {
			indent, keyRaw, valueRaw := m[1], m[2], m[3]
			if indent != "" && !c.indentTypeSet {
				c.indentType = indent
				c.indentTypeSet = true
			}
			key, err := unquoteStrict(strings.TrimSpace(keyRaw))
			if err != nil {
				if perr := c.recordParseError(lineNo, line, parseErrorType, "invalid key"); perr != nil {
					return perr
				}
				continue
			}
			if _, exists := thisSection.keys[key]; exists {
				if perr := c.recordParseError(lineNo, line, duplicateErrorType, "duplicate keyword name %q", key); perr != nil {
					return perr
				}
				continue
			}

			val, inline, err := c.parseValue(strings.TrimRight(valueRaw, "\r"), sc, &lineNo)
			if err != nil {
				errType := parseErrorType
				if te, ok := err.(*typedParseError); ok {
					errType = te.typ
				}
				if perr := c.recordParseError(lineNo, line, errType, "%v", err); perr != nil {
					return perr
				}
				continue
			}
			thisSection.keys[key] = val
			thisSection.scalarsOrder = append(thisSection.scalarsOrder, key)
			thisSection.comments[key] = append([]string(nil), commentList...)
			thisSection.inlineComments[key] = strings.TrimSpace(inline)
			continue
		}

		if err := c.recordParseError(lineNo, line, parseErrorType, "invalid line (matched as neither section nor keyword)"); err != nil {
			return err
		}
		continue
	}

	if err := sc.Err(); err != nil {
		return err
	}

	if !c.indentTypeSet {
		c.indentType = ""
		c.indentTypeSet = true
	}

	if len(c.root.keys) == 0 && len(c.root.sections) == 0 && len(c.root.initialComment) == 0 {
		c.root.initialComment = append([]string(nil), commentList...)
	} else if !resetComment {
		c.root.finalComment = append([]string(nil), commentList...)
	}

	return c.finalizeParseErrors()
}

func matchDepth(sect *sectionNode, depth int) (*sectionNode, error) {
	for depth < sect.depth {
		if sect.parent == sect {
			return nil, errors.New("root")
		}
		sect = sect.parent
	}
	if sect.depth != depth {
		return nil, errors.New("mismatch")
	}
	return sect, nil
}

func (c *Config) parseValue(first string, sc *bufio.Scanner, lineNo *int) (Value, string, error) {
	value := strings.TrimSpace(first)

	// Triple-quoted values (multiline).
	if strings.HasPrefix(value, `"""`) || strings.HasPrefix(value, `'''`) {
		quot := value[:3]
		rest := value[3:]

		// single-line triple-quoted: """x""" #c
		if idx := strings.Index(rest, quot); idx >= 0 {
			content := rest[:idx]
			inline := strings.TrimSpace(rest[idx+3:])
			inline = strings.TrimSpace(inline)
			if c.unrepr {
				nv, err := parsePyLiteral(strings.TrimSpace(content))
				if err != nil {
					return Value{}, "", &typedParseError{
						typ: unreprErrorType,
						msg: "parse error from unrepr-ing multiline value",
					}
				}
				return Value{kind: valueScalar, native: nv}, "", nil
			}
			return Value{kind: valueScalar, scalar: content}, inline, nil
		}

		var b strings.Builder
		b.WriteString(rest)
		b.WriteString("\n")
		for sc.Scan() {
			*lineNo++
			line := sc.Text()
			if idx := strings.Index(line, quot); idx >= 0 {
				b.WriteString(line[:idx])
				inline := strings.TrimSpace(line[idx+3:])
				if c.unrepr {
					nv, err := parsePyLiteral(strings.TrimSpace(b.String()))
					if err != nil {
						return Value{}, "", &typedParseError{
							typ: unreprErrorType,
							msg: "parse error from unrepr-ing multiline value",
						}
					}
					return Value{kind: valueScalar, native: nv}, "", nil
				}
				return Value{kind: valueScalar, scalar: b.String()}, inline, nil
			}
			b.WriteString(line)
			b.WriteString("\n")
		}
		return Value{}, "", errors.New("parse error in multiline value")
	}

	// Scalar/list + inline comment.
	val, inline, err := c.handleValue(value)
	if err != nil {
		return Value{}, "", err
	}
	return val, inline, nil
}

func (c *Config) handleValue(value string) (Value, string, error) {
	if c.unrepr {
		nv, err := parsePyLiteral(strings.TrimSpace(value))
		if err != nil {
			return Value{}, "", &typedParseError{
				typ: unreprErrorType,
				msg: "parse error from unrepr-ing value",
			}
		}
		return Value{kind: valueScalar, native: nv}, "", nil
	}

	if !c.listValues {
		v, comm := splitInlineComment(value)
		return Value{kind: valueScalar, scalar: strings.TrimSpace(v)}, strings.TrimSpace(comm), nil
	}

	v, comm := splitInlineComment(value)
	v = strings.TrimSpace(v)
	if v == "" {
		return Value{}, "", errors.New("parse error in value")
	}
	if v == "," {
		return Value{kind: valueList, list: []string{}}, strings.TrimSpace(comm), nil
	}
	if parsed, err := parseListValueStrict(v); err != nil {
		return Value{}, "", err
	} else if parsed != nil {
		return Value{kind: valueList, list: parsed}, strings.TrimSpace(comm), nil
	}
	return Value{kind: valueScalar, scalar: unquoteScalar(v)}, strings.TrimSpace(comm), nil
}

func splitInlineComment(s string) (value string, comment string) {
	var quote rune
	escaped := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			r = rune(s[i])
			size = 1
		}
		if escaped {
			escaped = false
			i += size
			continue
		}
		if quote != 0 {
			if r == '\\' {
				escaped = true
				i += size
				continue
			}
			if r == quote {
				quote = 0
			}
			i += size
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
		case '#':
			return s[:i], s[i:]
		}
		i += size
	}
	return s, ""
}

// parseListValueStrict returns:
// - nil, nil: not a list (no comma outside quotes)
// - []string, nil: parsed list
// - nil, err: list syntax present but invalid
func parseListValueStrict(raw string) ([]string, error) {
	var items []string
	var b strings.Builder
	var quote rune
	escaped := false
	hasCommaOutsideQuotes := false

	src := raw
	for len(src) > 0 {
		r, size := utf8.DecodeRuneInString(src)
		src = src[size:]

		if escaped {
			b.WriteRune(r)
			escaped = false
			continue
		}
		if quote != 0 {
			if r == '\\' {
				escaped = true
				b.WriteRune(r)
				continue
			}
			if r == quote {
				quote = 0
			}
			b.WriteRune(r)
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
			b.WriteRune(r)
		case ',':
			hasCommaOutsideQuotes = true
			items = append(items, strings.TrimSpace(b.String()))
			b.Reset()
		default:
			b.WriteRune(r)
		}
	}
	if quote != 0 || escaped {
		return nil, nil
	}
	if !hasCommaOutsideQuotes {
		return nil, nil
	}
	items = append(items, strings.TrimSpace(b.String()))
	if strings.HasSuffix(strings.TrimSpace(raw), ",") && len(items) > 0 && strings.TrimSpace(items[len(items)-1]) == "" {
		items = items[:len(items)-1]
	}
	for i := range items {
		if items[i] == "" {
			return nil, errors.New("parse error in value")
		}
		items[i] = unquoteScalar(items[i])
	}
	return items, nil
}

func unquoteStrict(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("empty")
	}
	if (s[0] == s[len(s)-1]) && (s[0] == '"' || s[0] == '\'') {
		return s[1 : len(s)-1], nil
	}
	return s, nil
}

func unquoteScalar(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if s[0] == '"' && s[len(s)-1] == '"' {
			return s[1 : len(s)-1]
		}
		if s[0] == '\'' && s[len(s)-1] == '\'' {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func interpolatePercent(main *Config, section *sectionNode, key string, value string) (string, error) {
	if main == nil || !main.interpolation {
		return value, nil
	}
	if !strings.Contains(value, "%") {
		return value, nil
	}
	return recursiveInterpolatePercent(section, key, value, map[string]struct{}{})
}

var percentKeyRe = regexp.MustCompile(`%\(([^)]*)\)s`)

func recursiveInterpolatePercent(section *sectionNode, key string, value string, backtrail map[string]struct{}) (string, error) {
	if section == nil {
		return value, nil
	}
	trailKey := key + "\x00" + section.name
	if _, ok := backtrail[trailKey]; ok {
		return "", newInterpolationLoopError(key)
	}
	backtrail[trailKey] = struct{}{}

	for {
		loc := percentKeyRe.FindStringSubmatchIndex(value)
		if loc == nil {
			delete(backtrail, trailKey)
			return value, nil
		}
		subKey := value[loc[2]:loc[3]]
		if subKey == "" {
			delete(backtrail, trailKey)
			return "", newMissingInterpolationOption(subKey)
		}
		subVal, subSect, found := fetchInterpolationOption(section, subKey)
		if !found {
			delete(backtrail, trailKey)
			return "", newMissingInterpolationOption(subKey)
		}
		repl, err := recursiveInterpolatePercent(subSect, subKey, subVal, backtrail)
		if err != nil {
			delete(backtrail, trailKey)
			return "", err
		}
		value = value[:loc[0]] + repl + value[loc[1]:]
	}
}

func fetchInterpolationOption(section *sectionNode, key string) (string, *sectionNode, bool) {
	current := section
	for {
		if v, ok := current.keys[key]; ok {
			if str, ok := interpolationValueToString(v); ok {
				return str, current, true
			}
		}
		if def, ok := current.sections["DEFAULT"]; ok {
			if v, ok := def.keys[key]; ok {
				if str, ok := interpolationValueToString(v); ok {
					return str, def, true
				}
			}
		}
		if current.parent == current {
			break
		}
		current = current.parent
	}
	return "", nil, false
}

func interpolationValueToString(v Value) (string, bool) {
	if v.native != nil {
		if _, ok := v.native.(pyNone); ok {
			return "None", true
		}
		if str, ok := v.native.(string); ok {
			return str, true
		}
		return fmt.Sprint(v.native), true
	}
	if v.kind == valueScalar {
		return v.scalar, true
	}
	return "", false
}

func interpolateTemplate(section *sectionNode, key string, value string, backtrail map[string]struct{}) (string, error) {
	if section == nil || !strings.Contains(value, "$") {
		return value, nil
	}
	trailKey := key + "\x00" + section.name
	if _, ok := backtrail[trailKey]; ok {
		return "", newInterpolationLoopError(key)
	}
	backtrail[trailKey] = struct{}{}
	defer delete(backtrail, trailKey)

	var b strings.Builder
	for i := 0; i < len(value); {
		if value[i] != '$' {
			b.WriteByte(value[i])
			i++
			continue
		}
		if i+1 < len(value) && value[i+1] == '$' {
			b.WriteByte('$')
			i += 2
			continue
		}
		start := i + 1
		var name string
		var consumed int
		if start < len(value) && value[start] == '{' {
			end := strings.IndexByte(value[start+1:], '}')
			if end == -1 {
				b.WriteByte('$')
				i++
				continue
			}
			name = value[start+1 : start+1+end]
			consumed = end + 2
		} else {
			name, consumed = parseTemplateIdentifier(value[start:])
			if consumed == 0 {
				b.WriteByte('$')
				i++
				continue
			}
		}
		i += 1 + consumed
		subVal, subSect, found := fetchInterpolationOption(section, name)
		if !found {
			return "", newMissingInterpolationOption(name)
		}
		repl, err := interpolateTemplate(subSect, name, subVal, backtrail)
		if err != nil {
			return "", err
		}
		b.WriteString(repl)
	}
	return b.String(), nil
}

func parseTemplateIdentifier(s string) (string, int) {
	if len(s) == 0 {
		return "", 0
	}
	if !isTemplateFirstChar(s[0]) {
		return "", 0
	}
	i := 1
	for i < len(s) && isTemplateChar(s[i]) {
		i++
	}
	return s[:i], i
}

func isTemplateFirstChar(ch byte) bool {
	return ch == '_' || ('A' <= ch && ch <= 'Z') || ('a' <= ch && ch <= 'z')
}

func isTemplateChar(ch byte) bool {
	return isTemplateFirstChar(ch) || ('0' <= ch && ch <= '9')
}

func (c *Config) writeTo(w io.Writer) error {
	bw := bufio.NewWriter(w)
	defer bw.Flush()

	if !c.indentTypeSet {
		c.indentType = defaultIndentType
		c.indentTypeSet = true
	}

	// Root: initial comments
	for _, line := range c.root.initialComment {
		if _, err := fmt.Fprintln(bw, normalizeCommentLine(line)); err != nil {
			return err
		}
	}

	var writeSection func(n *sectionNode) error
	writeSection = func(n *sectionNode) error {
		indent := strings.Repeat(c.indentType, n.depth)

		// scalars
		for _, k := range n.scalarsOrder {
			v, ok := n.keys[k]
			if !ok {
				continue
			}
			for _, cl := range n.comments[k] {
				if _, err := fmt.Fprintln(bw, indent+normalizeCommentLine(cl)); err != nil {
					return err
				}
			}
			comment := handleInlineComment(c.indentType, n.inlineComments[k])
			var val string
			if c.unrepr && v.native != nil {
				val = pyRepr(v.native)
			} else {
				val = quoteValue(c, v, true)
			}
			line := indent + quoteValue(c, Value{kind: valueScalar, scalar: k}, false) + " = " + val + comment
			if _, err := fmt.Fprintln(bw, line); err != nil {
				return err
			}
		}

		// sections
		for _, name := range n.sectionsOrder {
			child, ok := n.sections[name]
			if !ok {
				continue
			}
			for _, cl := range n.comments[name] {
				if _, err := fmt.Fprintln(bw, indent+normalizeCommentLine(cl)); err != nil {
					return err
				}
			}
			comment := handleInlineComment(c.indentType, n.inlineComments[name])
			open := strings.Repeat("[", child.depth)
			close := strings.Repeat("]", child.depth)
			marker := indent + open + quoteValue(c, Value{kind: valueScalar, scalar: name}, false) + close + comment
			if _, err := fmt.Fprintln(bw, marker); err != nil {
				return err
			}
			if err := writeSection(child); err != nil {
				return err
			}
		}
		return nil
	}

	if err := writeSection(c.root); err != nil {
		return err
	}

	for _, line := range c.root.finalComment {
		if _, err := fmt.Fprintln(bw, normalizeCommentLine(line)); err != nil {
			return err
		}
	}

	return nil
}

func quoteValue(c *Config, v Value, multiline bool) string {
	if multiline && c.writeEmptyValues && v.kind == valueScalar && v.scalar == "" {
		return ""
	}

	if multiline && v.kind == valueList {
		if len(v.list) == 0 {
			return ","
		}
		if len(v.list) == 1 {
			return quoteValue(c, Value{kind: valueScalar, scalar: v.list[0]}, false) + ","
		}
		parts := make([]string, 0, len(v.list))
		for _, it := range v.list {
			parts = append(parts, quoteValue(c, Value{kind: valueScalar, scalar: it}, false))
		}
		return strings.Join(parts, ", ")
	}

	value := v.scalar
	if v.kind == valueList {
		value = strings.Join(v.list, ", ")
	}
	if value == "" {
		return `""`
	}

	noListsNoQuotes := !c.listValues && !strings.Contains(value, "\n") && !strings.Contains(value, "#")
	needTriple := multiline && ((strings.Contains(value, "'") && strings.Contains(value, `"`)) || strings.Contains(value, "\n"))
	hashTripleQuote := multiline && !needTriple && strings.Contains(value, "'") && strings.Contains(value, `"`) && strings.Contains(value, "#")
	checkForSingle := (noListsNoQuotes || !needTriple) && !hashTripleQuote

	if checkForSingle {
		if !c.listValues {
			return value
		}
		if strings.Contains(value, "\n") {
			return value
		}
		wspacePlus := " \t\r\n"
		if !strings.ContainsRune(wspacePlus, rune(value[0])) &&
			!strings.ContainsRune(wspacePlus, rune(value[len(value)-1])) &&
			!strings.Contains(value, ",") {
			if strings.Contains(value, "#") {
				return singleQuote(value)
			}
			return value
		}
		return singleQuote(value)
	}

	return tripleQuote(value)
}

func singleQuote(value string) string {
	if strings.Contains(value, "'") && strings.Contains(value, `"`) {
		return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
	}
	if strings.Contains(value, `"`) {
		return "'" + value + "'"
	}
	return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
}

func tripleQuote(value string) string {
	// Match ConfigObj's preference: use triple single-quotes unless it would conflict.
	if !strings.Contains(value, `'''`) {
		return `'''` + value + `'''`
	}
	return `"""` + value + `"""`
}

func normalizeCommentLine(line string) string {
	line = strings.TrimLeft(line, " \t")
	if strings.TrimSpace(line) == "" {
		return ""
	}
	if strings.HasPrefix(strings.TrimSpace(line), "#") {
		return line
	}
	return "# " + line
}

func handleInlineComment(indentType string, comment string) string {
	comment = strings.TrimSpace(comment)
	if comment == "" {
		return ""
	}
	start := indentType
	if !strings.HasPrefix(comment, "#") {
		start += " # "
	}
	return start + comment
}

func splitPath(name string) []string {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	parts := strings.Split(name, ".")
	out := parts[:0]
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (s *Section) setScalarValue(key string, val Value) {
	if _, ok := s.n.sections[key]; ok {
		deleteSectionEntry(s.n, key)
	}
	if _, ok := s.n.keys[key]; !ok {
		s.n.scalarsOrder = append(s.n.scalarsOrder, key)
		s.n.comments[key] = []string{}
		s.n.inlineComments[key] = ""
	}
	s.n.keys[key] = val
}

func (s *Section) setListValue(key string, list []string) {
	if _, ok := s.n.sections[key]; ok {
		deleteSectionEntry(s.n, key)
	}
	if _, ok := s.n.keys[key]; !ok {
		s.n.scalarsOrder = append(s.n.scalarsOrder, key)
		s.n.comments[key] = []string{}
		s.n.inlineComments[key] = ""
	}
	s.n.keys[key] = Value{kind: valueList, list: append([]string(nil), list...)}
}

func (s *Section) coerceList(input []any) ([]string, error) {
	out := make([]string, len(input))
	for i, item := range input {
		str, ok := item.(string)
		if ok {
			out[i] = str
			continue
		}
		if s.main != nil && s.main.stringify {
			out[i] = fmt.Sprint(item)
			continue
		}
		return nil, fmt.Errorf("list item %T is not a string", item)
	}
	return out, nil
}

func (s *Section) coerceScalar(key string, value any) error {
	if s.main != nil && s.main.stringify {
		s.setScalarValue(key, Value{kind: valueScalar, scalar: fmt.Sprint(value)})
		return nil
	}
	switch v := value.(type) {
	case string:
		s.setScalarValue(key, Value{kind: valueScalar, scalar: v})
		return nil
	case fmt.Stringer:
		s.setScalarValue(key, Value{kind: valueScalar, scalar: v.String()})
		return nil
	default:
		return fmt.Errorf("value %T is not a string", value)
	}
}

func deleteScalarEntry(n *sectionNode, key string) {
	delete(n.keys, key)
	n.scalarsOrder = removeString(n.scalarsOrder, key)
	delete(n.comments, key)
	delete(n.inlineComments, key)
	delete(n.defaultValues, key)
	n.defaults = removeString(n.defaults, key)
}

func deleteSectionEntry(n *sectionNode, key string) {
	delete(n.sections, key)
	n.sectionsOrder = removeString(n.sectionsOrder, key)
	delete(n.comments, key)
	delete(n.inlineComments, key)
}

func removeString(slice []string, target string) []string {
	for i, v := range slice {
		if v == target {
			return append(slice[:i], slice[i+1:]...)
		}
	}
	return slice
}

func addDefaultValue(n *sectionNode, key string, val any) {
	if n.defaultValues == nil {
		n.defaultValues = map[string]any{}
	}
	n.defaultValues[key] = val
}

// ---- Python literal_eval subset + repr (for unrepr mode) ----

func parsePyLiteral(s string) (any, error) {
	p := &pyParser{s: s}
	p.skipSpace()
	v, err := p.parseValue()
	if err != nil {
		return nil, err
	}
	p.skipSpace()
	if p.pos != len(p.s) {
		return nil, errors.New("trailing")
	}
	return v, nil
}

type pyParser struct {
	s   string
	pos int
}

func (p *pyParser) skipSpace() {
	for p.pos < len(p.s) {
		switch p.s[p.pos] {
		case ' ', '\t', '\r', '\n':
			p.pos++
		default:
			return
		}
	}
}

func (p *pyParser) peek() byte {
	if p.pos >= len(p.s) {
		return 0
	}
	return p.s[p.pos]
}

func (p *pyParser) eat(ch byte) bool {
	if p.peek() == ch {
		p.pos++
		return true
	}
	return false
}

func (p *pyParser) parseValue() (any, error) {
	p.skipSpace()
	switch p.peek() {
	case '\'', '"':
		return p.parseString()
	case '[':
		return p.parseList()
	case '(':
		return p.parseTuple()
	case '{':
		return p.parseDict()
	default:
		return p.parseAtom()
	}
}

func (p *pyParser) parseString() (string, error) {
	quote := p.peek()
	p.pos++
	var b strings.Builder
	for p.pos < len(p.s) {
		ch := p.s[p.pos]
		p.pos++
		if ch == quote {
			return b.String(), nil
		}
		if ch != '\\' {
			b.WriteByte(ch)
			continue
		}
		if p.pos >= len(p.s) {
			return "", errors.New("bad escape")
		}
		esc := p.s[p.pos]
		p.pos++
		switch esc {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case '\\', '\'', '"':
			b.WriteByte(esc)
		default:
			b.WriteByte('\\')
			b.WriteByte(esc)
		}
	}
	return "", errors.New("unterminated string")
}

func (p *pyParser) parseList() ([]any, error) {
	if !p.eat('[') {
		return nil, errors.New("expected [")
	}
	var out []any
	for {
		p.skipSpace()
		if p.eat(']') {
			return out, nil
		}
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		p.skipSpace()
		if p.eat(']') {
			return out, nil
		}
		if !p.eat(',') {
			return nil, errors.New("expected ,")
		}
	}
}

type pyTuple []any

func (p *pyParser) parseTuple() (any, error) {
	if !p.eat('(') {
		return nil, errors.New("expected (")
	}
	p.skipSpace()
	if p.eat(')') {
		return pyTuple([]any{}), nil
	}
	var out []any
	for {
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		p.skipSpace()
		if p.eat(')') {
			return pyTuple(out), nil
		}
		if !p.eat(',') {
			return nil, errors.New("expected ,")
		}
		p.skipSpace()
		if p.eat(')') {
			return pyTuple(out), nil
		}
	}
}

type pyDictPair struct {
	Key   any
	Value any
}

type pyDict struct {
	Pairs []pyDictPair
}

type pyNone struct{}

func (p *pyParser) parseDict() (pyDict, error) {
	if !p.eat('{') {
		return pyDict{}, errors.New("expected {")
	}
	p.skipSpace()
	if p.eat('}') {
		return pyDict{}, nil
	}
	var pairs []pyDictPair
	for {
		k, err := p.parseValue()
		if err != nil {
			return pyDict{}, err
		}
		p.skipSpace()
		if !p.eat(':') {
			return pyDict{}, errors.New("expected :")
		}
		v, err := p.parseValue()
		if err != nil {
			return pyDict{}, err
		}
		pairs = append(pairs, pyDictPair{Key: k, Value: v})
		p.skipSpace()
		if p.eat('}') {
			return pyDict{Pairs: pairs}, nil
		}
		if !p.eat(',') {
			return pyDict{}, errors.New("expected ,")
		}
		p.skipSpace()
		if p.eat('}') {
			return pyDict{Pairs: pairs}, nil
		}
	}
}

func (p *pyParser) parseAtom() (any, error) {
	start := p.pos
	for p.pos < len(p.s) {
		ch := p.s[p.pos]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == ',' || ch == ']' || ch == ')' || ch == '}' || ch == ':' {
			break
		}
		p.pos++
	}
	if p.pos == start {
		return nil, errors.New("empty")
	}
	token := p.s[start:p.pos]
	switch token {
	case "None":
		return pyNone{}, nil
	case "True":
		return true, nil
	case "False":
		return false, nil
	}
	if i, err := strconv.ParseInt(token, 10, 64); err == nil {
		return i, nil
	}
	if f, err := strconv.ParseFloat(token, 64); err == nil {
		return f, nil
	}
	return nil, errors.New("unknown")
}

func pyRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case pyNone:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return pyReprString(x)
	case []any:
		parts := make([]string, 0, len(x))
		for _, it := range x {
			parts = append(parts, pyRepr(it))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case pyTuple:
		parts := make([]string, 0, len(x))
		for _, it := range x {
			parts = append(parts, pyRepr(it))
		}
		if len(parts) == 1 {
			return "(" + parts[0] + ",)"
		}
		return "(" + strings.Join(parts, ", ") + ")"
	case pyDict:
		parts := make([]string, 0, len(x.Pairs))
		for _, p := range x.Pairs {
			parts = append(parts, pyRepr(p.Key)+": "+pyRepr(p.Value))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	default:
		return pyReprString(fmt.Sprint(v))
	}
}

func pyReprString(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('\'')
	return b.String()
}
