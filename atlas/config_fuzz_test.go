package atlas

import (
	"os"
	"strings"
	"testing"
)

func FuzzExpandEnvBraced(f *testing.F) {
	seeds := []string{
		"",
		"plain yaml value",
		"$BARE_VAR",
		"${ATLAS_FUZZ_SET}",
		"$${ATLAS_FUZZ_SET}",
		"${ATLAS_FUZZ_UNSET:-default}",
		"${ATLAS_FUZZ_UNSET-foo:-bar}",
		"${UNCLOSED",
		"${}",
		"${:-fallback}",
		"${-fallback}",
		"$$${ATLAS_FUZZ_SET}",
		"$2a$10$bcryptHashValueWithDollars",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	const (
		setKey   = "ATLAS_FUZZ_SET"
		setVal   = "FUZZ_SECRET_ENV_VALUE_77"
		unsetKey = "ATLAS_FUZZ_UNSET_NEVER_DEFINED"
	)
	_ = os.Setenv(setKey, setVal)
	_ = os.Unsetenv(unsetKey)
	f.Cleanup(func() {
		_ = os.Unsetenv(setKey)
	})

	f.Fuzz(func(t *testing.T, input string) {
		// Must never panic or hang on arbitrary input.
		_ = expandEnvBraced(input)

		// Invariant 1: escaped $${VAR} emits literal ${VAR} and never expands.
		if !strings.Contains(input, "$") {
			escaped := input + "$${" + setKey + "}"
			got := expandEnvBraced(escaped)
			want := input + "${" + setKey + "}"
			if got != want {
				t.Fatalf("escaped var mismatch: got %q, want %q", got, want)
			}

			// Invariant 2: bare $VAR is left untouched (protects bcrypt hashes/passwords).
			bare := input + "$" + setKey
			if gotBare := expandEnvBraced(bare); gotBare != bare {
				t.Fatalf("bare var was modified: got %q, want %q", gotBare, bare)
			}
		}

		// Invariant 3: default fallback round-trips verbatim when it contains no '}'.
		if !strings.Contains(input, "}") {
			expr := "${" + unsetKey + ":-" + input + "}"
			if got := expandEnvBraced(expr); got != input {
				t.Fatalf("default fallback mismatch: expr=%q got=%q want=%q", expr, got, input)
			}
		}
	})
}
