package service

import (
	"os"
	"strings"
	"sync"
)

// tzdbVersion reports the IANA time zone database release in use.
//
// Stored beside every projected occurrence. When the host's tzdb is updated
// and a zone's rules change, occurrences carrying an older version can be
// found and recomputed, rather than silently disagreeing with the wall-clock
// time the user asked for.
var tzdbVersion = sync.OnceValue(func() string {
	// The Go runtime exposes no accessor for this, so read the version file
	// shipped alongside the zoneinfo the binary is using.
	for _, path := range []string{
		os.Getenv("ZONEINFO"),
		"/usr/share/zoneinfo/+VERSION",
		"/usr/share/zoneinfo/tzdata.zi",
	} {
		if path == "" || strings.HasSuffix(path, ".zip") {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if v := parseTZDBVersion(string(b)); v != "" {
			return v
		}
	}
	return "unknown"
})

func parseTZDBVersion(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// tzdata.zi opens with a comment naming the release.
		if after, ok := strings.CutPrefix(line, "# version"); ok {
			return strings.TrimSpace(after)
		}
		if !strings.HasPrefix(line, "#") {
			// A bare +VERSION file holds just the release, such as "2026a".
			if len(line) <= 16 {
				return line
			}
			return ""
		}
	}
	return ""
}
