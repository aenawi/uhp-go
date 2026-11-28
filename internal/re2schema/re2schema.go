// Package re2schema adapts the vendored UHP schema for a validator that
// compiles its patterns with Go's regexp package.
//
// The schema is JSON Schema 2020-12, whose `pattern` is an ECMA-262 regular
// expression, and Go's regexp is RE2, which is not. The two agree on almost
// everything, and from 2026-08-11 to 2026-10-04 the schema used nothing they
// disagree on. 2026-10-19 does: the name of a plugin, in Plugin and in
// PluginManifest, is held to a pattern that opens with a negative lookahead,
// which RE2 deliberately does not implement. The validator these tests use
// compiles every pattern when it compiles the schema, so that one construct
// fails the whole document — every object, not only the two that carry it.
//
// The vendored file is not edited. It stays byte-identical to upstream's, which
// is the property uhp.SchemaJSON exists to have. What changes is the copy these
// tests compile: each pattern RE2 cannot read is swapped for one it can that
// accepts exactly the same strings, and a pattern with no recorded equivalent
// is an error rather than a skip, so the next one upstream adds is noticed the
// day the schema is refreshed.
//
// Reported upstream as harnessrouter#767, with the replacement below. When the
// published schema stops using the lookahead, Adapt leaves it alone — the
// pattern then compiles — and the entry here can go.
package re2schema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Equivalents maps each pattern of the normative schema that RE2 cannot compile
// to an RE2 pattern that accepts exactly the same strings.
//
// Exactly the same, and tested to be: see TestEquivalentsAcceptTheSameStrings,
// which holds each replacement to an independent statement of what the
// original means. An approximation would make the tests that use this agree
// with a schema nobody published.
var Equivalents = map[string]string{
	// A plugin's name (Plugins §2, Agent Plugins 1.0.0): lower-case letters,
	// digits, dots and hyphens, starting and ending with a letter or digit,
	// with no "--" and no ".." anywhere. The lookahead says the last part.
	//
	// Without one, the name is runs of letters and digits joined by runs of
	// separators, and a separator run with no doubled character is one that
	// alternates: ".", "-", ".-", "-.", ".-.", and so on. That is all the
	// replacement says.
	`^(?!.*(--|\.\.))[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`: `^[a-z0-9]+(?:(?:\.(?:-\.)*-?|-(?:\.-)*\.?)[a-z0-9]+)*$`,
}

// Adapt returns schema with every pattern RE2 cannot compile replaced by its
// entry in [Equivalents]. A pattern that RE2 cannot compile and that has no
// entry is an error naming it, so that an addition upstream is a failure to
// read rather than a validator that panics or quietly accepts everything.
//
// It looks at `pattern` values and `patternProperties` keys, the two places a
// 2020-12 schema puts a regular expression.
func Adapt(schema string) (string, error) {
	dec := json.NewDecoder(strings.NewReader(schema))
	// Numbers stay as written, so a `minimum` or a `maxLength` survives the
	// round trip as the integer it was rather than as a float64.
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return "", fmt.Errorf("re2schema: parse schema: %w", err)
	}

	var unknown []string
	adapted := walk(doc, &unknown)
	if len(unknown) > 0 {
		sort.Strings(unknown)
		unknown = slices.Compact(unknown)
		return "", fmt.Errorf("re2schema: %d pattern(s) RE2 cannot compile and no equivalent is recorded for: %s",
			len(unknown), strings.Join(unknown, "; "))
	}

	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	// A pattern is full of characters the default encoder escapes for HTML;
	// the validator reads either form, and the unescaped one is legible in a
	// failure message.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(adapted); err != nil {
		return "", fmt.Errorf("re2schema: encode schema: %w", err)
	}
	return out.String(), nil
}

func walk(node any, unknown *[]string) any {
	switch n := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(n))
		for k, v := range n {
			switch k {
			case "pattern":
				if s, ok := v.(string); ok {
					out[k] = replace(s, unknown)
					continue
				}
			case "patternProperties":
				if props, ok := v.(map[string]any); ok {
					adapted := make(map[string]any, len(props))
					for pk, pv := range props {
						adapted[replace(pk, unknown)] = walk(pv, unknown)
					}
					out[k] = adapted
					continue
				}
			}
			out[k] = walk(v, unknown)
		}
		return out
	case []any:
		out := make([]any, len(n))
		for i, v := range n {
			out[i] = walk(v, unknown)
		}
		return out
	default:
		return node
	}
}

func replace(pattern string, unknown *[]string) string {
	if _, err := regexp.Compile(pattern); err == nil {
		return pattern
	}
	if eq, ok := Equivalents[pattern]; ok {
		return eq
	}
	*unknown = append(*unknown, pattern)
	return pattern
}
