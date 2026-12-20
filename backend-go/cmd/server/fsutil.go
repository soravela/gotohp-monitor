package main

import (
	"fmt"
	"gotohp-monitor/internal/catalog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// readDirNames lists the immediate sub-directory names of root (library mounts).
func readDirNames(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		// Same rule as the scanner, so Synology folders such as @eaDir (and
		// anything listed in IGNORE_DIRS) never appear as a selectable mount.
		if e.IsDir() && !catalog.SkipDir(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// mountDir returns the on-disk path of a library mount.
func mountDir(root, name string) string { return filepath.Join(root, name) }

// humanBytes formats a byte count the way the UI expects (e.g. "1.2 GB").
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// intOf coerces a settings value to an int with a fallback.
func intOf(v any, def int) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return def
}

func fileExists(p string) bool {
	if p == "" {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}
