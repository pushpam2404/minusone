package sim

import (
	"os"
	"strconv"
	"testing"
)

// TestSeeds plays a few hundred seeds. SEED=n replays one with its full log.
func TestSeeds(t *testing.T) {
	if s := os.Getenv("SEED"); s != "" {
		seed, _ := strconv.ParseUint(s, 10, 64)
		_, err := Run(Config{Seed: seed, Log: func(kind, text string) { t.Logf("%-8s %s", kind, text) }})
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	var total Report
	for seed := range uint64(300) {
		rep, err := Run(Config{Seed: seed})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		total.Add(rep)
	}
	t.Logf("%+v", total)
}
