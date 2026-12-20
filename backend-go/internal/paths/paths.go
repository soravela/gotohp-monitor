// Package paths implements the /library-relative prefix rules from Python app/paths.py.
// Empty prefix = whole library. Deeper rule wins; at equal depth exclude wins.
package paths

import (
	"errors"
	"sort"
	"strings"
)

// Norm normalises a path prefix: trims, converts backslashes, drops empty and
// "." segments, and rejects "..".
func Norm(value string) (string, error) {
	text := strings.TrimSpace(value)
	text = strings.ReplaceAll(text, "\\", "/")
	parts := make([]string, 0, 8)
	for _, part := range strings.Split(text, "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return "", errors.New("路径不能包含 ..：" + value)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "/"), nil
}

// Clean normalises a list of prefixes, dropping invalid and duplicate entries.
func Clean(values []string) []string {
	result := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, v := range values {
		prefix, err := Norm(v)
		if err != nil {
			continue
		}
		if !seen[prefix] {
			seen[prefix] = true
			result = append(result, prefix)
		}
	}
	return result
}

// Covers reports whether prefix covers path (prefix "" covers everything).
func Covers(prefix, path string) bool {
	return prefix == "" || path == prefix || strings.HasPrefix(path, prefix+"/")
}

// Depth returns the nesting depth of a prefix (0 for the whole library).
func Depth(prefix string) int {
	if prefix == "" {
		return 0
	}
	return strings.Count(prefix, "/") + 1
}

// Minimal removes prefixes already covered by another prefix.
func Minimal(prefixes []string) []string {
	uniq := make(map[string]bool, len(prefixes))
	for _, p := range prefixes {
		uniq[p] = true
	}
	sorted := make([]string, 0, len(uniq))
	for p := range uniq {
		sorted = append(sorted, p)
	}
	sort.Slice(sorted, func(i, j int) bool {
		di, dj := Depth(sorted[i]), Depth(sorted[j])
		if di != dj {
			return di < dj
		}
		return sorted[i] < sorted[j]
	})
	result := make([]string, 0, len(sorted))
	for _, prefix := range sorted {
		covered := false
		for _, kept := range result {
			if Covers(kept, prefix) {
				covered = true
				break
			}
		}
		if !covered {
			result = append(result, prefix)
		}
	}
	sort.Strings(result)
	return result
}

// InScope reports whether path is in scope. The deepest matching rule wins;
// at equal depth, exclude wins.
func InScope(path string, include, exclude []string) bool {
	bestIn := -1
	for _, p := range include {
		if Covers(p, path) && Depth(p) > bestIn {
			bestIn = Depth(p)
		}
	}
	if bestIn < 0 {
		return false
	}
	bestEx := -1
	for _, p := range exclude {
		if Covers(p, path) && Depth(p) > bestEx {
			bestEx = Depth(p)
		}
	}
	return bestIn > bestEx
}

// Toggle adds/removes a folder rule, clearing deeper rules first.
func Toggle(include, exclude []string, path string, on bool) ([]string, []string) {
	normalized, err := Norm(path)
	if err != nil {
		normalized = path
	}
	inc := make([]string, 0, len(include))
	for _, p := range include {
		if !Covers(normalized, p) {
			inc = append(inc, p)
		}
	}
	exc := make([]string, 0, len(exclude))
	for _, p := range exclude {
		if !Covers(normalized, p) {
			exc = append(exc, p)
		}
	}
	if InScope(normalized, inc, exc) != on {
		if on {
			inc = append(inc, normalized)
		} else {
			exc = append(exc, normalized)
		}
	}
	sort.Strings(inc)
	sort.Strings(exc)
	return inc, exc
}

// State returns the tree checkbox state: on / off / partial.
func State(path string, include, exclude []string) string {
	on := InScope(path, include, exclude)
	// When the node is ON, any deeper EXCLUDE rule makes it partial; when OFF,
	// any deeper INCLUDE rule makes it partial.
	opposite := include
	if on {
		opposite = exclude
	}
	for _, p := range opposite {
		if Covers(path, p) && p != path {
			return "partial"
		}
	}
	if on {
		return "on"
	}
	return "off"
}
