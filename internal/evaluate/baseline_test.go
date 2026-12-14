package evaluate

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sagart-cactus/sprintfoundry/internal/checks"
	"github.com/sagart-cactus/sprintfoundry/internal/container"
	"github.com/sagart-cactus/sprintfoundry/internal/demo"
	"github.com/sagart-cactus/sprintfoundry/internal/gitimport"
)

func TestBaselineAgainstTheDemoBase(t *testing.T) {
	w := newWorld(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	// The base is the demo's parent commit, where the export does not exist.
	store := filepath.Join(t.TempDir(), "store.git")
	parent, err := demo.SeedStore(ctx, store)
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	var tarball bytes.Buffer
	if err := gitimport.Archive(ctx, store, parent, &tarball); err != nil {
		t.Fatalf("archive base: %v", err)
	}
	base, err := w.cli.Build(ctx, &tarball, container.BuildOptions{Dockerfile: w.spec.Build.Dockerfile, Network: "none"})
	if err != nil {
		t.Fatalf("build base: %v", err)
	}

	req := w.request("fixed")
	req.Candidate = base
	report, err := Baseline(ctx, w.cli, req)
	if err != nil {
		t.Fatalf("Baseline: %v", err)
	}

	flags := func(want map[string]checks.Baseline) map[string]string {
		t.Helper()
		out := map[string]string{}
		for _, r := range checks.CompareBaseline(report, want) {
			out[r.ID] = r.Flag
		}
		return out
	}

	right := flags(map[string]checks.Baseline{"export-owner": checks.BaselineFails, "page-still-works": checks.BaselinePasses})
	for id, flag := range right {
		if (id == "export-owner" || id == "page-still-works") && flag != "" {
			t.Errorf("%s flagged %q, want no flag; report %+v", id, flag, report.Checks)
		}
	}
	if len(right) != len(w.suite.Checks) {
		t.Fatalf("compared %d checks, want %d", len(right), len(w.suite.Checks))
	}

	wrong := flags(map[string]checks.Baseline{"export-owner": checks.BaselinePasses, "page-still-works": checks.BaselineFails})
	if !strings.Contains(wrong["export-owner"], "fails on the unchanged application") {
		t.Errorf("export-owner flag = %q", wrong["export-owner"])
	}
	if !strings.Contains(wrong["page-still-works"], "passes on the unchanged application") {
		t.Errorf("page-still-works flag = %q", wrong["page-still-works"])
	}
}
