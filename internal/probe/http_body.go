package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/result"
)

const (
	maxBody        = 1 << 20
	codeMismatch   = "mismatch"
	codeMissing    = "missing"
	codeTooLarge   = "too_large"
	codeBodyFailed = "body_read_failed"
)

// BodyAssertion selects one operation. Raw JSON distinguishes explicit null
// from an omitted comparison value.
type BodyAssertion struct {
	Path          string            `json:"path,omitempty"`
	Equals        json.RawMessage   `json:"equals,omitempty"`
	NotEquals     json.RawMessage   `json:"notEquals,omitempty"`
	Contains      json.RawMessage   `json:"contains,omitempty"`
	Exists        *bool             `json:"exists,omitempty"`
	OneOf         []json.RawMessage `json:"oneOf,omitempty"`
	MaxAgeSeconds int               `json:"maxAgeSeconds,omitempty"`
	Text          *string           `json:"text,omitempty"`
}

type bodyAssertion struct {
	path   string
	tokens []pathToken
	op     string
	want   any
}

type pathToken struct {
	field string
	index int
}

var jsonPathPattern = regexp.MustCompile(
	`^(?:[A-Za-z0-9_@-]+|\[[0-9]+\])(?:\.[A-Za-z0-9_@-]+|\[[0-9]+\])*$`,
)

func compileBody(input []BodyAssertion) ([]bodyAssertion, error) {
	out := make([]bodyAssertion, 0, len(input))
	for _, spec := range input {
		assertion, err := compileAssertion(spec)
		if err != nil {
			return nil, err
		}
		out = append(out, assertion)
	}
	return out, nil
}

func compileAssertion(spec BodyAssertion) (bodyAssertion, error) {
	assertion := bodyAssertion{path: spec.Path}
	operations := 0
	for _, comparison := range []struct {
		op  string
		raw json.RawMessage
	}{{"equals", spec.Equals}, {"notEquals", spec.NotEquals}, {"contains", spec.Contains}} {
		if comparison.raw == nil {
			continue
		}
		operations++
		want, ok := parseJSON(comparison.raw)
		if !ok {
			return bodyAssertion{}, errors.New("invalid HTTP assertion JSON")
		}
		assertion.op, assertion.want = comparison.op, want
	}
	for _, operation := range nonComparisonOps(spec) {
		operations++
		assertion.op, assertion.want = operation.op, operation.want
	}
	if operations != 1 {
		return bodyAssertion{}, errors.New("HTTP assertion requires one operation")
	}
	if spec.OneOf != nil {
		if len(spec.OneOf) == 0 {
			return bodyAssertion{}, errors.New("HTTP oneOf requires values")
		}
		want := make([]any, 0, len(spec.OneOf))
		for _, raw := range spec.OneOf {
			value, ok := parseJSON(raw)
			if !ok {
				return bodyAssertion{}, errors.New("invalid HTTP assertion JSON")
			}
			want = append(want, value)
		}
		assertion.want = want
	}
	if spec.Text != nil {
		if spec.Path != "" {
			return bodyAssertion{}, errors.New("HTTP text assertion has a path")
		}
		return assertion, nil
	}
	if spec.MaxAgeSeconds < 0 || int64(spec.MaxAgeSeconds) > int64((1<<63-1)/time.Second) {
		return bodyAssertion{}, errors.New("invalid HTTP maximum age")
	}
	tokens, err := parsePath(spec.Path)
	assertion.tokens = tokens
	return assertion, err
}

type bodyOperation struct {
	op   string
	want any
}

func nonComparisonOps(spec BodyAssertion) []bodyOperation {
	var ops []bodyOperation
	if spec.Exists != nil {
		ops = append(ops, bodyOperation{"exists", *spec.Exists})
	}
	if spec.OneOf != nil {
		ops = append(ops, bodyOperation{op: "oneOf"})
	}
	if spec.MaxAgeSeconds != 0 {
		ops = append(
			ops,
			bodyOperation{"maxAgeSeconds", time.Duration(spec.MaxAgeSeconds) * time.Second},
		)
	}
	if spec.Text != nil {
		ops = append(ops, bodyOperation{"text", *spec.Text})
	}
	return ops
}

func parsePath(path string) ([]pathToken, error) {
	if len(path) > 253 || !jsonPathPattern.MatchString(path) {
		return nil, errors.New("invalid HTTP assertion path")
	}
	var tokens []pathToken
	for path != "" {
		path = strings.TrimPrefix(path, ".")
		if path[0] == '[' {
			end := strings.IndexByte(path, ']')
			index, err := strconv.Atoi(path[1:end])
			if err != nil {
				return nil, errors.New("invalid HTTP assertion index")
			}
			tokens = append(tokens, pathToken{index: index})
			path = path[end+1:]
			continue
		}
		end := strings.IndexAny(path, ".[")
		if end < 0 {
			end = len(path)
		}
		tokens = append(tokens, pathToken{field: path[:end]})
		path = path[end:]
	}
	return tokens, nil
}

func parseJSON(body []byte) (any, bool) {
	if !json.Valid(body) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var value any
	err := decoder.Decode(&value)
	return value, err == nil
}

func readBody(ctx context.Context, reader io.Reader) ([]byte, string) {
	body, err := io.ReadAll(io.LimitReader(reader, maxBody+1))
	if err != nil {
		return nil, failureCode(ctx, err, codeBodyFailed)
	}
	if len(body) > maxBody {
		return nil, codeTooLarge
	}
	return body, result.OK
}

func checkBody(body []byte, assertions []bodyAssertion, allowNonJSON bool, now time.Time) string {
	root, valid := parseJSON(body)
	for _, assertion := range assertions {
		if assertion.op == "text" {
			if strings.TrimSpace(string(body)) != assertion.want {
				return codeMismatch
			}
			continue
		}
		if !valid && !allowNonJSON {
			return "invalid_json"
		}
		value, found := assertion.lookup(root)
		reason := assertion.check(value, found, now)
		if reason != result.OK {
			return result.Reason(reason, result.JSONPath(assertion.path))
		}
	}
	return result.OK
}

func (a bodyAssertion) lookup(value any) (any, bool) {
	for _, token := range a.tokens {
		if token.field != "" {
			fields, ok := value.(map[string]any)
			if !ok {
				return nil, false
			}
			value, ok = fields[token.field]
			if !ok {
				return nil, false
			}
		} else {
			items, ok := value.([]any)
			if !ok || token.index >= len(items) {
				return nil, false
			}
			value = items[token.index]
		}
	}
	return value, true
}

func (a bodyAssertion) check(value any, found bool, now time.Time) string {
	if !found {
		if a.op == "exists" && a.want == false {
			return result.OK
		}
		return codeMissing
	}
	var pass bool
	switch a.op {
	case "exists":
		pass = a.want == true
	case "equals":
		pass = reflect.DeepEqual(value, a.want)
	case "notEquals":
		pass = !reflect.DeepEqual(value, a.want)
	case "contains":
		pass = jsonContains(value, a.want)
	case "oneOf":
		pass = jsonContains(a.want, value)
	case "maxAgeSeconds":
		pass = recentTimestamp(value, a.want, now)
	}
	if pass {
		return result.OK
	}
	return codeMismatch
}

func jsonContains(value, item any) bool {
	switch container := value.(type) {
	case string:
		part, ok := item.(string)
		return ok && strings.Contains(container, part)
	case []any:
		return slices.ContainsFunc(container, func(candidate any) bool {
			return reflect.DeepEqual(candidate, item)
		})
	default:
		return false
	}
}

func recentTimestamp(value, maxAge any, now time.Time) bool {
	limit, validAge := maxAge.(time.Duration)
	raw, ok := value.(string)
	stamp, err := time.Parse(time.RFC3339, raw)
	age := now.Sub(stamp)
	return validAge && ok && err == nil && age >= -time.Minute && age <= limit
}
