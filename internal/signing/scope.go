package signing

import (
	"fmt"
	"regexp"
	"strings"
)

// Scopes are opaque permission strings, "<name>[:<resource>]", where name
// is dotted ("whatsapp.read", "events.subscribe", "cron.run") and '*' is a
// wildcard in either part. Shipyard's gateway only compares them; what a
// resource means (a chat, a job, a topic) is up to the service behind the
// route, which receives the client's scopes and narrows further.

var scopeNameRe = regexp.MustCompile(`^[a-z*][a-z0-9_.*-]{0,63}$`)

// ValidateScope checks the syntax of a scope or required-scope string.
func ValidateScope(s string) error {
	name, res, hasRes := strings.Cut(s, ":")
	if !scopeNameRe.MatchString(name) {
		return fmt.Errorf("scope %q: name must be lower-case dotted words (e.g. whatsapp.read), '*' allowed", s)
	}
	if hasRes && (res == "" || len(res) > 256 || strings.ContainsAny(res, " \t\n,")) {
		return fmt.Errorf("scope %q: resource must be 1-256 chars without spaces or commas", s)
	}
	return nil
}

// Grants reports whether a client holding any of grants may use a route
// that requires `required`.
//
//   - The names must match (globs on the grant side).
//   - A required scope without a resource ("whatsapp.read") is satisfied by
//     any grant of that name, whatever its resource: the service behind the
//     route enforces the resource itself.
//   - A required resource ("cron.run:backup") must match the grant's
//     resource glob; a grant without a resource covers every flat resource.
//   - A hierarchical resource, one with '/' ("whatsapp.read:n2/<chat>"), is
//     covered only by a grant that spells the same hierarchy: as many
//     segments, each matched by its own glob ("whatsapp.read:n2/*",
//     "whatsapp.read:*/*"). A flat grant — no resource, or one without
//     '/', such as "whatsapp.read" or "whatsapp.read:*" — never covers it,
//     so adding a level to a service's resources grants nothing that the
//     operator did not spell out.
func Grants(grants []string, required string) bool {
	rName, rRes, rHas := strings.Cut(required, ":")
	for _, g := range grants {
		gName, gRes, gHas := strings.Cut(g, ":")
		if !Glob(gName, rName) {
			continue
		}
		if !rHas {
			return true
		}
		if strings.Contains(rRes, "/") {
			if gHas && globSegments(gRes, rRes) {
				return true
			}
			continue
		}
		if !gHas || (!strings.Contains(gRes, "/") && Glob(gRes, rRes)) {
			return true
		}
	}
	return false
}

// globSegments matches a '/'-separated resource segment by segment; '*'
// never crosses a '/'.
func globSegments(pattern, s string) bool {
	ps, ss := strings.Split(pattern, "/"), strings.Split(s, "/")
	if len(ps) != len(ss) {
		return false
	}
	for i := range ps {
		if !Glob(ps[i], ss[i]) {
			return false
		}
	}
	return true
}

// Glob matches s against pattern, where '*' matches any run of characters
// (including none) and everything else is literal.
func Glob(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return strings.HasSuffix(s, parts[len(parts)-1])
}
