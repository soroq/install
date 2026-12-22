package main

// server_id_rule.go keeps every id the CLI sends for a NEW release or patch inside the rule the
// control plane enforces for new ids. Until that rule existed the default ids kept whatever letters
// the app id had, so an app id with a non-ASCII letter produced a default id the server now refuses --
// after the build, at registration.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// serverIDRule is the control plane's rule for new app, release and patch ids, shown verbatim in
// refusals so the developer can check an id against it.
const serverIDRule = `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`

var serverIDPattern = regexp.MustCompile(serverIDRule)

// serverIDHashLen is the length of the hash suffix that keeps rewritten ids distinct.
const serverIDHashLen = 10

// generatedID returns the id the CLI mints for raw, where legacy is the id CLI v0.16.0 and older
// minted for the same input.
//
// When raw is plain ASCII and legacy already satisfies the rule, legacy is returned unchanged, so every
// id the CLI has generated for such projects is generated identically today. Otherwise the id is
// rebuilt from the ASCII characters of legacy plus a short hash of raw. The hash is what keeps two
// names that differ only in the characters that had to be dropped from collapsing into one id, and what
// keeps the id non-empty when nothing else survives. The result is a pure function of its inputs.
func generatedID(raw, legacy string) string {
	if isASCII(raw) && serverIDPattern.MatchString(legacy) {
		return legacy
	}
	sum := sha256.Sum256([]byte(raw))
	suffix := hex.EncodeToString(sum[:])[:serverIDHashLen]

	var b strings.Builder
	prevDash := false
	for _, r := range legacy {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_':
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	// The rule wants a letter or digit first; the stem also leaves room for "-<hash>" within 128.
	stem := strings.Trim(b.String(), "-._")
	if maxStem := 128 - 1 - serverIDHashLen; len(stem) > maxStem {
		stem = strings.TrimRight(stem[:maxStem], "-._")
	}
	if stem == "" {
		return "id-" + suffix
	}
	return stem + "-" + suffix
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// validateNewID refuses a developer-supplied id for a NEW release or patch that the control plane
// would refuse at registration, before anything is built. It must not be applied to an id that names
// an existing release or patch: the server never re-checks those, and ids registered before the rule
// keep working.
func validateNewID(flagName, value string) error {
	value = strings.TrimSpace(value)
	if value == "" || serverIDPattern.MatchString(value) {
		return nil
	}
	return fmt.Errorf(
		"--%s %q is not an id the Soroq control plane accepts for a new release or patch.\n"+
			"  Rule: %s\n"+
			"  That is: 1 to 128 characters, starting with an ASCII letter or digit, then only ASCII letters, digits,\n"+
			"  '.', '_' and '-'. Choose an id inside the rule, or omit --%s and let soroq derive one.\n"+
			"  Nothing has been built or registered.",
		flagName, value, serverIDRule, flagName)
}

// validateNewReleaseID is validateNewID for --release-id on a release command. Re-running a release
// under the id this project already recorded for the platform is a retry of an existing release, not
// a new id, so an id registered before the rule existed is let through.
func validateNewReleaseID(projectDir, platform, value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if state, err := loadProjectCLIState(projectDir); err == nil {
		if rec := recordedReleaseFor(platform, state); rec != nil && strings.TrimSpace(rec.ReleaseID) == value {
			return nil
		}
	}
	return validateNewID("release-id", value)
}

// derivedReleaseID turns the id the `--platforms` path composes from the project identity into the id
// to use. A project whose recorded release for the platform carries exactly the composed id keeps it:
// that release was registered under the old spelling, and `soroq patch` must still find it.
func derivedReleaseID(projectDir, platform, composed string) string {
	safe := generatedID(composed, composed)
	if safe == composed {
		return composed
	}
	if state, err := loadProjectCLIState(projectDir); err == nil {
		if rec := recordedReleaseFor(platform, state); rec != nil && strings.TrimSpace(rec.ReleaseID) == composed {
			return composed
		}
	}
	return safe
}
