// Parity harness: compares Go pipeline output against the Python reference
// implementation on the same fixtures. Run: python3 scripts/parity.py
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"

	_ "modernc.org/sqlite"

	"gotohp-monitor/internal/pipeline"
)

type fixture struct {
	Rows     []pipeline.Asset  `json:"rows"`
	Settings pipeline.Settings `json:"settings"`
	Mounts   []string          `json:"mounts"`
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: parity <fixture.json>")
		os.Exit(2)
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		panic(err)
	}
	var f fixture
	if err := json.Unmarshal(data, &f); err != nil {
		panic(err)
	}
	snap := pipeline.BuildSnapshot(f.Rows, f.Settings, f.Mounts, nil)
	out := map[string]any{
		"units":  snap.Units,
		"total":  snap.Total,
		"mounts": snap.MountStats,
		"kinds":  snap.Kinds,
		"queued": len(snap.Queued),
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		panic(err)
	}
	_ = context.Background()
	_ = sql.ErrNoRows
}
