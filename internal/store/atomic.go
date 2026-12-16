package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
)

// Update operators and preconditions exist because `patch` was a lost update.
// It read a document, merged in Go, and wrote the whole thing back, so two
// concurrent patches of different fields kept only one of them. The core hit
// the same problem first: cron's claim() compare-and-sets a job's next run in
// one UPDATE precisely so two tickers cannot fire it twice. Applications had
// no way to say the same thing.
//
// Both are primitives rather than query features: they remove read-modify-write
// races from every caller, and userland cannot implement them safely — a script
// that reads, adds one, and writes back is the very race being fixed.

var (
	ErrBadOperator  = errors.New("unknown update operator")
	ErrBadPatch     = errors.New("invalid patch document")
	ErrOverflow     = errors.New("numeric overflow")
	ErrOperandType  = errors.New("operator does not apply to this value")
	ErrPrecondition = errors.New("precondition failed")
	ErrConcurrent   = errors.New("document changed concurrently, retries exhausted")
)

// TopLevelOperatorError reports a patch whose top-level key is an operator
// ({"$inc":{"count":2}}, the Mongo shape) rather than a field. Operators nest
// under the field they act on; accepting the Mongo shape would store a literal
// "$inc" field and silently skip the update.
type TopLevelOperatorError struct {
	Key     string
	Operand any
}

func (e *TopLevelOperatorError) Error() string {
	return fmt.Sprintf("top-level operator %q is not a field; nest it under the field: {\"field\":{%q:...}}", e.Key, e.Key)
}

func (e *TopLevelOperatorError) Is(target error) bool { return target == ErrBadPatch }

// Suggestion rewrites the Mongo shape {"$inc":{"count":2}} into the nested one
// {"count":{"$inc":2}} when the operand is an object of fields; otherwise it
// returns a generic nested example.
func (e *TopLevelOperatorError) Suggestion() string {
	if m, ok := e.Operand.(map[string]any); ok && len(m) > 0 {
		if _, known := operators[e.Key]; known {
			fixed := make(map[string]any, len(m))
			for f, v := range m {
				fixed[f] = map[string]any{e.Key: v}
			}
			if b, err := json.Marshal(fixed); err == nil {
				return string(b)
			}
		}
	}
	return `{"count":{"$inc":1}}`
}

// checkPatchKeys rejects top-level $-prefixed keys, so a patch can never
// create a field an agent would later misread as an operator.
func checkPatchKeys(fields map[string]any) error {
	for k, v := range fields {
		if strings.HasPrefix(k, "$") {
			return &TopLevelOperatorError{Key: k, Operand: v}
		}
	}
	return nil
}

// MixedOperatorError reports a patch value that looks like an operator object
// but is not exactly one operator: {"count":{"$inc":1,"note":"hi"}} or
// {"count":{"$inc":1,"$set":5}}. Storing it literally would silently skip the
// update and corrupt the field's type, so it is rejected instead.
type MixedOperatorError struct {
	Field string
	Keys  []string // all keys of the offending object, sorted
}

func (e *MixedOperatorError) Error() string {
	return fmt.Sprintf("field %q: an operator object must have exactly one key, got %s (known operators: %s)",
		e.Field, strings.Join(e.Keys, ", "), strings.Join(Operators(), ", "))
}

func (e *MixedOperatorError) Is(target error) bool {
	return target == ErrBadOperator || target == ErrBadPatch
}

// Suggestion shows the single-operator shape, using the first known operator
// among the offending keys. Separate operators belong in separate patches.
func (e *MixedOperatorError) Suggestion() string {
	op := "$inc"
	for _, k := range e.Keys {
		if _, ok := operators[k]; ok {
			op = k
			break
		}
	}
	field, _ := json.Marshal(e.Field)
	return fmt.Sprintf(`{%s:{%q:<operand>}}`, field, op)
}

// checkOperatorObjects rejects, at the top level of each patch field, an
// object with more than one key that is an operator expression gone wrong: it
// contains a known operator, or every key is $-prefixed. Plain objects (no
// known operator, at least one ordinary key) stay plain values, so nested data
// that merely contains a "$" key keeps working. Single-key objects are left to
// asOperator/applyOperator.
func checkOperatorObjects(fields map[string]any) error {
	for f, v := range fields {
		m, ok := v.(map[string]any)
		if !ok || len(m) < 2 {
			continue
		}
		known, allDollar := false, true
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
			if _, ok := operators[k]; ok {
				known = true
			}
			if !strings.HasPrefix(k, "$") {
				allDollar = false
			}
		}
		if known || allDollar {
			sort.Strings(keys)
			return &MixedOperatorError{Field: f, Keys: keys}
		}
	}
	return nil
}

// operators is deliberately closed and small. Each one earned its place by
// appearing in a real codebase's SQL, where it was expressed as an atomic
// UPDATE that no document store could serve.
var operators = map[string]struct{}{
	"$inc": {}, "$append": {}, "$push": {}, "$setIfEmpty": {},
}

// Operators lists the supported update operators, for help text and errors.
func Operators() []string { return []string{"$append", "$inc", "$push", "$setIfEmpty"} }

// asOperator reports whether a patch value is an operator expression: an object
// whose single key is one of the known operators. A plain object is still a
// plain value, so existing documents that happen to contain objects are safe.
func asOperator(v any) (string, any, bool) {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return "", nil, false
	}
	for k, operand := range m {
		if !strings.HasPrefix(k, "$") {
			return "", nil, false
		}
		return k, operand, true
	}
	return "", nil, false
}

// applyOperator computes a field's new value from its current one. A missing
// field is treated as the operator's identity: incrementing an absent counter
// yields the operand, appending to an absent string yields the operand.
func applyOperator(op string, cur any, operand any) (any, error) {
	if _, known := operators[op]; !known {
		return nil, fmt.Errorf("%w: %s (known: %s)", ErrBadOperator, op, strings.Join(Operators(), ", "))
	}
	switch op {
	case "$inc":
		delta, ok := toFloat(operand)
		if !ok {
			return nil, fmt.Errorf("%w: $inc needs a number, got %s", ErrOperandType, jsonType(operand))
		}
		if cur == nil {
			return delta, nil
		}
		base, ok := toFloat(cur)
		if !ok {
			return nil, fmt.Errorf("%w: $inc on a field of type %s", ErrOperandType, jsonType(cur))
		}
		sum := base + delta
		if math.IsInf(sum, 0) || math.IsNaN(sum) {
			return nil, fmt.Errorf("%w: $inc would overflow the number range", ErrOverflow)
		}
		return sum, nil

	case "$append":
		suffix, ok := operand.(string)
		if !ok {
			return nil, fmt.Errorf("%w: $append needs a string, got %s", ErrOperandType, jsonType(operand))
		}
		if cur == nil {
			return suffix, nil
		}
		base, ok := cur.(string)
		if !ok {
			return nil, fmt.Errorf("%w: $append on a field of type %s", ErrOperandType, jsonType(cur))
		}
		return base + suffix, nil

	case "$push":
		if cur == nil {
			return []any{operand}, nil
		}
		base, ok := cur.([]any)
		if !ok {
			return nil, fmt.Errorf("%w: $push on a field of type %s", ErrOperandType, jsonType(cur))
		}
		return append(append([]any{}, base...), operand), nil

	case "$setIfEmpty":
		if isEmpty(cur) {
			return operand, nil
		}
		return cur, nil
	}
	return nil, ErrBadOperator
}

// isEmpty is what "$setIfEmpty" and "--if-absent" both mean: the field is
// missing, null, or the empty string. A zero number and false are values.
func isEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	}
	return false
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// PatchOptions carries preconditions. They are checked against the document a
// patch is about to be applied to, and the write only lands on that exact
// document — so a precondition that held when it was checked still holds when
// the write commits.
//
// Conditions are ANDed. There is deliberately no OR, matching the store's
// query surface: an either/or guard belongs in the caller's control flow, not
// in a predicate language growing inside bkn.
type PatchOptions struct {
	If       map[string]string // field must equal this value, compared as text
	IfAbsent []string          // field must be missing, null, or empty
}

func (o PatchOptions) empty() bool { return len(o.If) == 0 && len(o.IfAbsent) == 0 }

// check evaluates the preconditions against a document.
func (o PatchOptions) check(doc map[string]any) error {
	for field, want := range o.If {
		got, present := doc[field]
		if !present {
			return fmt.Errorf("%w: %s is absent, want %q", ErrPrecondition, field, want)
		}
		if !ifEqual(got, want) {
			return fmt.Errorf("%w: %s is %s, want %s", ErrPrecondition, field, jsonText(got), want)
		}
	}
	for _, field := range o.IfAbsent {
		if !isEmpty(doc[field]) {
			return fmt.Errorf("%w: %s is %q, want it absent", ErrPrecondition, field, asText(doc[field]))
		}
	}
	return nil
}

// jsonText renders a value as JSON so null, "" and 10 are told apart in errors.
func jsonText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// ifEqual is the typed comparison behind --if. The wanted text is matched
// against the stored value's own type:
//   - null:   only the spelling `null` (never "" — use --if-absent for "empty")
//   - number: numeric, so `10` == `10.0` == `1e1`
//   - bool:   `true` / `false`
//   - string: exact text, or a JSON quoted string ("10" pins a string)
//
// A string field still matches its raw text, so `--if status=open` and a
// string field holding "10" matched by `--if code=10` keep working.
func ifEqual(got any, want string) bool {
	switch t := got.(type) {
	case nil:
		return want == "null"
	case string:
		if t == want {
			return true
		}
		var q string
		if strings.HasPrefix(want, `"`) && json.Unmarshal([]byte(want), &q) == nil {
			return q == t
		}
		return false
	case bool:
		return want == asText(t)
	}
	if g, ok := toFloat(got); ok {
		var w float64
		if json.Unmarshal([]byte(want), &w) == nil {
			return g == w
		}
		return false
	}
	return asText(got) == want
}

// asText renders a scalar the way --where does, so `--if status=ok` compares
// the same way a filter would.
func asText(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		if t == float64(int64(t)) {
			return fmt.Sprintf("%d", int64(t))
		}
		return fmt.Sprintf("%g", t)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// jsonType names a decoded JSON value the way a JSON author would, so errors
// never leak Go type names such as map[string]interface {}.
func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64, float32, int, int32, int64, uint, uint32, uint64, json.Number:
		return "number"
	}
	return "unknown"
}
