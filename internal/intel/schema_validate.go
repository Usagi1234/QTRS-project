package intel

import (
	"bytes"
	_ "embed" // canonical_schema.json
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// canonicalSchemaJSON is a byte-identical copy of schemas/news-report.v1.schema.json.
//
//go:embed canonical_schema.json
var canonicalSchemaJSON []byte

// maxSchemaDepth bounds schema recursion (guards against $ref cycles).
const maxSchemaDepth = 64

var (
	canonicalOnce      sync.Once
	canonicalValidator *schemaValidator
	canonicalErr       error
)

// ValidateCanonicalSchema validates raw JSON against the embedded canonical
// news-report.v1 JSON Schema (bounded Draft 2020-12 subset). It must run before
// typed decoding. Failures are *ValidationError with Code malformed_json,
// invalid_datetime or schema_violation. Unsupported schema constructs and
// embedded-schema load failures fail closed with a non-ValidationError error.
func ValidateCanonicalSchema(raw []byte) error {
	canonicalOnce.Do(func() {
		canonicalValidator, canonicalErr = newSchemaValidator(canonicalSchemaJSON)
	})
	if canonicalErr != nil {
		return fmt.Errorf("intel: canonical schema unavailable: %w", canonicalErr)
	}
	return canonicalValidator.Validate(raw)
}

// annotationKeywords carry no validation semantics and are ignored.
var annotationKeywords = map[string]struct{}{
	"$schema": {}, "$id": {}, "title": {}, "description": {},
	"default": {}, "examples": {}, "deprecated": {},
	"$defs": {}, // definitions are only evaluated through $ref
}

// evalOrder fixes keyword evaluation order so error codes are deterministic
// (type first; format before pattern so non-UTC timestamps report invalid_datetime).
var evalOrder = []string{
	"$ref", "type", "const", "enum", "format", "pattern",
	"minLength", "maxLength", "minimum", "maximum", "minItems", "maxItems",
	"required", "properties", "additionalProperties", "items",
	"allOf", "anyOf", "not", "if",
}

var supportedKeywords = func() map[string]struct{} {
	m := map[string]struct{}{"then": {}} // "then" is evaluated together with "if"
	for _, k := range evalOrder {
		m[k] = struct{}{}
	}
	return m
}()

// unsupportedError marks a schema construct outside the supported subset.
type unsupportedError struct{ msg string }

func (e *unsupportedError) Error() string { return "unsupported schema construct: " + e.msg }

func unsupported(format string, args ...any) error {
	return &unsupportedError{msg: fmt.Sprintf(format, args...)}
}

type schemaValidator struct {
	root     map[string]any
	patterns sync.Map // string -> *regexp.Regexp
}

func newSchemaValidator(schemaRaw []byte) (*schemaValidator, error) {
	doc, err := decodeJSON(schemaRaw)
	if err != nil {
		return nil, fmt.Errorf("parse schema: %w", err)
	}
	root, ok := doc.(map[string]any)
	if !ok {
		return nil, errors.New("schema root must be an object")
	}
	return &schemaValidator{root: root}, nil
}

// decodeJSON parses exactly one JSON value, keeping numbers as json.Number.
func decodeJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after top-level value")
	}
	return v, nil
}

// Validate checks raw against the schema.
func (v *schemaValidator) Validate(raw []byte) error {
	inst, err := decodeJSON(raw)
	if err != nil {
		return invalid("malformed_json", "request body is not valid JSON", nil)
	}
	err = v.validate(v.root, inst, "", 0)
	var unsup *unsupportedError
	if errors.As(err, &unsup) {
		return fmt.Errorf("intel: schema evaluation failed closed: %w", err)
	}
	return err
}

func violation(path, format string, args ...any) error {
	loc := path
	if loc == "" {
		loc = "/"
	}
	return invalid("schema_violation", loc+": "+fmt.Sprintf(format, args...), loc)
}

func datetimeViolation(path, value string) error {
	loc := path
	if loc == "" {
		loc = "/"
	}
	return invalid("invalid_datetime", loc+" must be UTC Z date-time", value)
}

func isValidationError(err error) bool {
	var ve *ValidationError
	return errors.As(err, &ve)
}

var pointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")

func childPath(path, token string) string { return path + "/" + pointerEscaper.Replace(token) }

func (v *schemaValidator) validate(schema, inst any, path string, depth int) error {
	if depth > maxSchemaDepth {
		return unsupported("schema nesting exceeds %d", maxSchemaDepth)
	}
	switch s := schema.(type) {
	case bool:
		if !s {
			return violation(path, "schema is false")
		}
		return nil
	case map[string]any:
		return v.validateObject(s, inst, path, depth)
	default:
		return unsupported("subschema must be object or boolean, got %T", schema)
	}
}

func (v *schemaValidator) validateObject(s map[string]any, inst any, path string, depth int) error {
	for k := range s {
		if _, ok := annotationKeywords[k]; ok {
			continue
		}
		if _, ok := supportedKeywords[k]; !ok {
			return unsupported("keyword %q", k)
		}
	}
	for _, kw := range evalOrder {
		val, ok := s[kw]
		if !ok {
			continue
		}
		if err := v.applyKeyword(kw, val, s, inst, path, depth); err != nil {
			return err
		}
	}
	return nil
}

func (v *schemaValidator) applyKeyword(kw string, val any, s map[string]any, inst any, path string, depth int) error {
	switch kw {
	case "$ref":
		return v.applyRef(val, inst, path, depth)
	case "type":
		return applyType(val, inst, path)
	case "const":
		if !jsonEqual(val, inst) {
			return violation(path, "must equal const value")
		}
	case "enum":
		list, ok := val.([]any)
		if !ok {
			return unsupported("enum must be an array")
		}
		for _, candidate := range list {
			if jsonEqual(candidate, inst) {
				return nil
			}
		}
		return violation(path, "value not in enum")
	case "format":
		return applyFormat(val, inst, path)
	case "pattern":
		return v.applyPattern(val, inst, path)
	case "minLength", "maxLength":
		return applyLength(kw, val, inst, path)
	case "minimum", "maximum":
		return applyBound(kw, val, inst, path)
	case "minItems", "maxItems":
		return applyItemCount(kw, val, inst, path)
	case "required":
		return applyRequired(val, inst, path)
	case "properties":
		return v.applyProperties(val, inst, path, depth)
	case "additionalProperties":
		return v.applyAdditionalProperties(val, s, inst, path, depth)
	case "items":
		return v.applyItems(val, inst, path, depth)
	case "allOf":
		return v.applyAllOf(val, inst, path, depth)
	case "anyOf":
		return v.applyAnyOf(val, inst, path, depth)
	case "not":
		err := v.validate(val, inst, path, depth+1)
		switch {
		case err == nil:
			return violation(path, "must not match subschema")
		case isValidationError(err):
			return nil
		default:
			return err
		}
	case "if":
		return v.applyIf(val, s, inst, path, depth)
	}
	return nil
}

func (v *schemaValidator) applyRef(val, inst any, path string, depth int) error {
	ref, ok := val.(string)
	if !ok {
		return unsupported("$ref must be a string")
	}
	name, ok := strings.CutPrefix(ref, "#/$defs/")
	if !ok || name == "" || strings.Contains(name, "/") {
		return unsupported("$ref %q (only #/$defs/<name> is supported)", ref)
	}
	defs, ok := v.root["$defs"].(map[string]any)
	if !ok {
		return unsupported("$ref %q: root has no $defs", ref)
	}
	target, ok := defs[name]
	if !ok {
		return unsupported("$ref %q: definition not found", ref)
	}
	return v.validate(target, inst, path, depth+1)
}

func instanceType(inst any) string {
	switch inst.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Number:
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return ""
}

func isInteger(inst any) bool {
	n, ok := inst.(json.Number)
	if !ok {
		return false
	}
	f, err := strconv.ParseFloat(n.String(), 64)
	return err == nil && !math.IsInf(f, 0) && f == math.Trunc(f)
}

func applyType(val, inst any, path string) error {
	var names []string
	switch t := val.(type) {
	case string:
		names = []string{t}
	case []any:
		for _, e := range t {
			name, ok := e.(string)
			if !ok {
				return unsupported("type array must contain strings")
			}
			names = append(names, name)
		}
	default:
		return unsupported("type must be string or array of strings")
	}
	got := instanceType(inst)
	matched := false
	for _, name := range names {
		switch name {
		case "string", "number", "boolean", "object", "array", "null":
			matched = matched || got == name
		case "integer":
			matched = matched || isInteger(inst)
		default:
			return unsupported("type %q", name)
		}
	}
	if !matched {
		return violation(path, "expected type %s, got %s", strings.Join(names, "|"), got)
	}
	return nil
}

func applyFormat(val, inst any, path string) error {
	format, ok := val.(string)
	if !ok || format != "date-time" {
		return unsupported("format %v", val)
	}
	str, ok := inst.(string)
	if !ok {
		return nil
	}
	if !strings.HasSuffix(str, "Z") {
		return datetimeViolation(path, str)
	}
	if _, err := time.Parse(time.RFC3339Nano, str); err != nil {
		return datetimeViolation(path, str)
	}
	return nil
}

func (v *schemaValidator) applyPattern(val, inst any, path string) error {
	pattern, ok := val.(string)
	if !ok {
		return unsupported("pattern must be a string")
	}
	str, ok := inst.(string)
	if !ok {
		return nil
	}
	var re *regexp.Regexp
	if cached, hit := v.patterns.Load(pattern); hit {
		re = cached.(*regexp.Regexp)
	} else {
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			return unsupported("pattern %q: %v", pattern, err)
		}
		v.patterns.Store(pattern, compiled)
		re = compiled
	}
	if !re.MatchString(str) {
		return violation(path, "does not match pattern %s", pattern)
	}
	return nil
}

func schemaCount(kw string, val any) (int, error) {
	n, ok := val.(json.Number)
	if !ok {
		return 0, unsupported("%s must be a number", kw)
	}
	i, err := strconv.ParseInt(n.String(), 10, 32)
	if err != nil || i < 0 {
		return 0, unsupported("%s must be a non-negative integer", kw)
	}
	return int(i), nil
}

func applyLength(kw string, val, inst any, path string) error {
	limit, err := schemaCount(kw, val)
	if err != nil {
		return err
	}
	str, ok := inst.(string)
	if !ok {
		return nil
	}
	n := utf8.RuneCountInString(str) // JSON Schema counts code points
	if kw == "minLength" && n < limit {
		return violation(path, "length %d below minLength %d", n, limit)
	}
	if kw == "maxLength" && n > limit {
		return violation(path, "length %d above maxLength %d", n, limit)
	}
	return nil
}

func applyBound(kw string, val, inst any, path string) error {
	bound, ok := val.(json.Number)
	if !ok {
		return unsupported("%s must be a number", kw)
	}
	limit, err := strconv.ParseFloat(bound.String(), 64)
	if err != nil {
		return unsupported("%s value %q", kw, bound)
	}
	num, ok := inst.(json.Number)
	if !ok {
		return nil
	}
	f, err := strconv.ParseFloat(num.String(), 64)
	if err != nil || math.IsNaN(f) {
		return violation(path, "number out of representable range")
	}
	if kw == "minimum" && f < limit {
		return violation(path, "%s below minimum %s", num, bound)
	}
	if kw == "maximum" && f > limit {
		return violation(path, "%s above maximum %s", num, bound)
	}
	return nil
}

func applyItemCount(kw string, val, inst any, path string) error {
	limit, err := schemaCount(kw, val)
	if err != nil {
		return err
	}
	arr, ok := inst.([]any)
	if !ok {
		return nil
	}
	if kw == "minItems" && len(arr) < limit {
		return violation(path, "%d items below minItems %d", len(arr), limit)
	}
	if kw == "maxItems" && len(arr) > limit {
		return violation(path, "%d items above maxItems %d", len(arr), limit)
	}
	return nil
}

func applyRequired(val, inst any, path string) error {
	names, ok := val.([]any)
	if !ok {
		return unsupported("required must be an array")
	}
	obj, ok := inst.(map[string]any)
	if !ok {
		return nil
	}
	for _, n := range names {
		name, ok := n.(string)
		if !ok {
			return unsupported("required must contain strings")
		}
		if _, present := obj[name]; !present {
			return violation(path, "missing required property %q", name)
		}
	}
	return nil
}

func (v *schemaValidator) applyProperties(val, inst any, path string, depth int) error {
	props, ok := val.(map[string]any)
	if !ok {
		return unsupported("properties must be an object")
	}
	obj, ok := inst.(map[string]any)
	if !ok {
		return nil
	}
	for name, sub := range props {
		child, present := obj[name]
		if !present {
			continue
		}
		if err := v.validate(sub, child, childPath(path, name), depth+1); err != nil {
			return err
		}
	}
	return nil
}

func (v *schemaValidator) applyAdditionalProperties(val any, s map[string]any, inst any, path string, depth int) error {
	obj, ok := inst.(map[string]any)
	if !ok {
		return nil
	}
	props, _ := s["properties"].(map[string]any)
	for name, child := range obj {
		if _, declared := props[name]; declared {
			continue
		}
		if b, isBool := val.(bool); isBool && !b {
			return violation(childPath(path, name), "additional property not allowed")
		}
		if err := v.validate(val, child, childPath(path, name), depth+1); err != nil {
			return err
		}
	}
	return nil
}

func (v *schemaValidator) applyItems(val, inst any, path string, depth int) error {
	if _, isList := val.([]any); isList {
		return unsupported("items must be a schema, not an array")
	}
	arr, ok := inst.([]any)
	if !ok {
		return nil
	}
	for i, el := range arr {
		if err := v.validate(val, el, childPath(path, strconv.Itoa(i)), depth+1); err != nil {
			return err
		}
	}
	return nil
}

func (v *schemaValidator) applyAllOf(val, inst any, path string, depth int) error {
	subs, ok := val.([]any)
	if !ok {
		return unsupported("allOf must be an array")
	}
	for _, sub := range subs {
		if err := v.validate(sub, inst, path, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func (v *schemaValidator) applyAnyOf(val, inst any, path string, depth int) error {
	subs, ok := val.([]any)
	if !ok {
		return unsupported("anyOf must be an array")
	}
	var datetimeErr error
	for _, sub := range subs {
		err := v.validate(sub, inst, path, depth+1)
		if err == nil {
			return nil
		}
		var ve *ValidationError
		if !errors.As(err, &ve) {
			return err
		}
		if ve.Code == "invalid_datetime" && datetimeErr == nil {
			datetimeErr = err
		}
	}
	if datetimeErr != nil {
		return datetimeErr
	}
	return violation(path, "does not match any allowed schema")
}

func (v *schemaValidator) applyIf(cond any, s map[string]any, inst any, path string, depth int) error {
	err := v.validate(cond, inst, path, depth+1)
	if err != nil {
		if isValidationError(err) {
			return nil // condition false; "else" is unsupported and rejected earlier
		}
		return err
	}
	then, ok := s["then"]
	if !ok {
		return nil
	}
	return v.validate(then, inst, path, depth+1)
}

// jsonEqual compares decoded JSON values; numbers compare by numeric value.
func jsonEqual(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		fx, errX := strconv.ParseFloat(x.String(), 64)
		fy, errY := strconv.ParseFloat(y.String(), 64)
		return errX == nil && errY == nil && fx == fy
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !jsonEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, xv := range x {
			yv, present := y[k]
			if !present || !jsonEqual(xv, yv) {
				return false
			}
		}
		return true
	default:
		return a == b
	}
}
