package re2schema

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/aenawi/uhp-go/uhp"
)

// pluginNameMeans is the plugin-name pattern of the 2026-10-19 schema,
// restated as code rather than as a regular expression:
//
//	^(?!.*(--|\.\.))[a-z0-9]([a-z0-9.-]*[a-z0-9])?$
//
// It is the independent half of the equivalence check. The replacement cannot
// be tested against the original by running the original — the original is
// exactly what Go cannot run — so it is tested against this instead, which
// says in plain terms what the original says in lookahead.
func pluginNameMeans(s string) bool {
	if s == "" {
		return false
	}
	alnum := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' }
	for i := 0; i < len(s); i++ {
		if c := s[i]; !alnum(c) && c != '.' && c != '-' {
			return false
		}
	}
	if !alnum(s[0]) || !alnum(s[len(s)-1]) {
		return false
	}
	return !strings.Contains(s, "--") && !strings.Contains(s, "..")
}

// TestEquivalentsAcceptTheSameStrings enumerates every string up to eight
// characters over an alphabet that exercises each rule — a letter, a digit,
// both separators, and two characters the name forbids — and requires the RE2
// replacement to agree with the meaning on every one of them.
//
// Eight characters is 2,015,539 strings. The longest construct the pattern
// distinguishes is a separator run between two letters, so lengths well past
// any run the rules can tell apart are covered; the replacement was also
// checked against the original itself, in an engine with lookahead, over every
// string to length ten before it was written down.
func TestEquivalentsAcceptTheSameStrings(t *testing.T) {
	original := `^(?!.*(--|\.\.))[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	replacement, ok := Equivalents[original]
	if !ok {
		t.Fatalf("no equivalent recorded for the plugin-name pattern")
	}
	re := regexp.MustCompile(replacement)

	const alphabet = "a0.-A_"
	const maxLen = 8
	buf := make([]byte, 0, maxLen)
	var checked, mismatched int
	var enumerate func()
	enumerate = func() {
		s := string(buf)
		checked++
		if re.MatchString(s) != pluginNameMeans(s) {
			mismatched++
			if mismatched <= 5 {
				t.Errorf("%q: replacement says %v, the original means %v",
					s, re.MatchString(s), pluginNameMeans(s))
			}
		}
		if len(buf) == maxLen {
			return
		}
		for i := range len(alphabet) {
			buf = append(buf, alphabet[i])
			enumerate()
			buf = buf[:len(buf)-1]
		}
	}
	enumerate()
	if mismatched > 0 {
		t.Fatalf("%d of %d strings disagree", mismatched, checked)
	}
}

// TestTheVendoredSchemaAdaptsCompletely is the check that fails when upstream
// adds a pattern RE2 cannot read: Adapt refuses it, by name.
func TestTheVendoredSchemaAdaptsCompletely(t *testing.T) {
	adapted, err := Adapt(uhp.SchemaJSON)
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := json.Unmarshal([]byte(adapted), &doc); err != nil {
		t.Fatalf("adapted schema is not JSON: %v", err)
	}
	if strings.Contains(adapted, "(?!") {
		t.Errorf("adapted schema still carries a lookahead")
	}
}

func TestAPatternWithNoEquivalentIsAnErrorNamingIt(t *testing.T) {
	_, err := Adapt(`{"$defs": {"X": {"type": "string", "pattern": "^(?=a)a$"}}}`)
	if err == nil || !strings.Contains(err.Error(), "^(?=a)a$") {
		t.Fatalf("Adapt = %v, want an error naming the pattern", err)
	}
	_, err = Adapt(`{"patternProperties": {"(?<=x)y": {}}}`)
	if err == nil || !strings.Contains(err.Error(), "(?<=x)y") {
		t.Fatalf("Adapt = %v, want an error naming the patternProperties key", err)
	}
}

func TestAPatternRE2CanReadIsLeftAlone(t *testing.T) {
	adapted, err := Adapt(`{"pattern": "^chrn_", "minimum": 1}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(adapted, `"pattern":"^chrn_"`) || !strings.Contains(adapted, `"minimum":1`) {
		t.Errorf("adapted = %s, want the pattern and the integer unchanged", adapted)
	}
}
