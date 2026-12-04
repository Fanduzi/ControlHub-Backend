package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestGitCatalogUsesCommittedDeclaration(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	git("init", "-q")
	path := filepath.Join(repo, model.GitServiceCatalogPath)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func() {
		git("add", "--", model.GitServiceCatalogPath)
		git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	}
	read := func(ref string) model.GitServiceScan { return readGitScan(t.Context(), repo, ref, "fixture") }

	write(`{"service":{"declaredTeam":"Catalog team","database":{"system":"catalog-dev","value":"mysql"}}}`)
	commit()
	write(`{"service":null}`)
	first := read("HEAD")
	if first.Result != model.CollectorScanResultComplete || first.Service == nil || first.Service.DeclaredTeam != "Catalog team" || first.Validate() != nil {
		t.Fatalf("dirty working tree changed the committed declaration: %+v", first)
	}
	t.Run("checkout wins over ambient Git directory", func(t *testing.T) {
		other := t.TempDir()
		git("init", "-q", other)
		t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
		t.Setenv("GIT_WORK_TREE", other)
		got := readGitScan(t.Context(), repo, "HEAD", "fixture")
		if got.Result != model.CollectorScanResultComplete || got.Revision != first.Revision || got.Service == nil {
			t.Fatalf("ambient repository displaced the configured checkout: %+v", got)
		}
	})
	commit()
	absent := read("HEAD")
	if absent.Result != model.CollectorScanResultComplete || absent.Service != nil || absent.Revision == first.Revision {
		t.Fatalf("explicit complete omission: %+v", absent)
	}
	write(`{"service":null,"service":null}`)
	commit()
	if got := read("HEAD"); got.Result != model.CollectorScanResultIncomplete || got.Service != nil {
		t.Fatalf("ambiguous manifest was interpreted as an authoritative omission: %+v", got)
	}
	write(strings.Repeat(" ", model.MaxGitServiceCatalogBytes+1) + `{"service":null}`)
	commit()
	if got := read("HEAD"); got.Result != model.CollectorScanResultIncomplete {
		t.Fatalf("oversized manifest was not classified as incomplete: %+v", got)
	}
	git("rm", "--", model.GitServiceCatalogPath)
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "remove fixture")
	if got := read("HEAD"); got.Result != model.CollectorScanResultIncomplete {
		t.Fatalf("missing manifest counted as an omission: %+v", got)
	}
	if got := read("not-a-commit"); got.Result != model.CollectorScanResultFailed || got.Revision != "" {
		t.Fatalf("failed Git lookup was not classified: %+v", got)
	}
	t.Run("multi-dependency manifest parsing and validation", func(t *testing.T) {
		decl, ok := parseServiceDeclaration([]byte(`{"service":{"declaredTeam":"Platform","dependencies":[{"system":"catalog-dev","value":"pg"},{"system":"catalog-dev","value":"redis"}]}}`))
		if !ok || decl == nil || len(decl.EffectiveDependencies()) != 2 {
			t.Fatalf("multi-dependency manifest failed to parse: ok=%t decl=%+v", ok, decl)
		}
		raw, err := json.Marshal(decl)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"database"`) {
			t.Fatalf("dependencies-only declaration must omit empty database object: %s", raw)
		}
		if _, ok := parseServiceDeclaration([]byte(`{"service":{"declaredTeam":"Platform","dependencies":[]}}`)); ok {
			t.Fatal("explicit empty dependencies array must be rejected")
		}
		if _, ok := parseServiceDeclaration([]byte(`{"service":{"declaredTeam":"Platform","dependencies":[{"system":"catalog-dev","value":"dup"},{"system":"catalog-dev","value":"dup"}]}}`)); ok {
			t.Fatal("duplicate dependency manifest must be rejected")
		}
		if _, ok := parseServiceDeclaration([]byte(`{"service":{"declaredTeam":"Platform"}}`)); ok {
			t.Fatal("manifest without dependencies must be rejected")
		}
	})
}
