//go:build integration

package git_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekogravitycat/gits/internal/adapter/fsys"
	"github.com/nekogravitycat/gits/internal/adapter/git"
	"github.com/nekogravitycat/gits/internal/adapter/manifest"
	"github.com/nekogravitycat/gits/internal/app"
	"github.com/nekogravitycat/gits/internal/domain"
)

type quietLog struct{ t *testing.T }

func (quietLog) Verbosef(string, ...any)           {}
func (l quietLog) Warnf(f string, a ...any)        { l.t.Logf(f, a...) }
func (quietLog) Progress(string, int, int, string) {}
func (quietLog) ProgressDone()                     {}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commit(t *testing.T, dir, content string) string {
	t.Helper()
	write(t, filepath.Join(dir, "file"), content)
	run(t, dir, "add", "-A")
	run(t, dir, "commit", "-m", content)
	return run(t, dir, "rev-parse", "HEAD")
}

func isolateGitConfig(t *testing.T) {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	write(t, cfg, "[user]\n\tname = t\n\temail = t@example.invalid\n"+
		"[init]\n\tdefaultBranch = main\n[protocol \"file\"]\n\tallow = always\n")
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func TestPinnedRepo_EndToEnd(t *testing.T) {
	isolateGitConfig(t)
	ctx := context.Background()
	root := t.TempDir()
	sub, up, ws := filepath.Join(root, "sub"), filepath.Join(root, "up"), filepath.Join(root, "ws")
	for _, d := range []string{sub, up, ws} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	run(t, sub, "init")
	subV1 := commit(t, sub, "sub v1")
	run(t, up, "init")
	run(t, up, "submodule", "add", filepath.ToSlash(sub), "proto")
	v1 := commit(t, up, "v1")
	run(t, up, "tag", "-a", "v1.3.0", "-m", "v1.3.0") // annotated: must peel to the commit
	commit(t, sub, "sub v2")
	run(t, filepath.Join(up, "proto"), "pull", "origin", "main")
	v2 := commit(t, up, "v2")

	dir := filepath.Join(ws, "lobby")
	env := &app.Env{
		Workspace: ws, Git: git.New(app.DefaultTimeout, quietLog{t}), FS: fsys.New(),
		Store: manifest.New(), Log: quietLog{t},
	}
	setRef := func(ref string) {
		body := "version: 2\nrepos:\n  - name: lobby\n    url: " + filepath.ToSlash(up) + "\n"
		if ref != "" {
			body += "    ref: " + ref + "\n"
		}
		write(t, filepath.Join(ws, app.ManifestName), body)
	}
	head := func() string { return run(t, dir, "rev-parse", "HEAD") }
	up1 := func() app.RepoResult {
		t.Helper()
		res, err := app.Up(ctx, env, app.Global{Yes: true}, app.UpOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return res.Sync.Repos[0]
	}
	status := func() domain.RepoStatus {
		t.Helper()
		res, err := app.Status(ctx, env, app.Global{}, app.StatusOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return res.Repos[0]
	}

	// A wrong ref on a new machine leaves nothing, not a checkout of main.
	setRef("v9.9.9")
	res, err := app.Clone(ctx, env, app.Global{Yes: true}, app.CloneOptions{})
	if err != nil || res.Repos[0].Code != domain.ErrRefNotFound {
		t.Fatalf("clone with a bad ref: %+v, %v", res, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("unfinished clone left behind: %v", err)
	}

	// 1: a new machine lands on the ref with matching submodules.
	setRef("v1.3.0")
	up1()
	if head() != v1 || run(t, filepath.Join(dir, "proto"), "rev-parse", "HEAD") != subV1 {
		t.Fatalf("clone did not land on v1.3.0")
	}

	// 2 and 3: new upstream commits do not move it, and status is content.
	commit(t, up, "v2.1")
	if got := up1(); got.Action != app.ActionUpToDate || head() != v1 {
		t.Fatalf("up moved a pinned repo: %+v", got)
	}
	if got := status(); got.State != domain.StateClean {
		t.Fatalf("status = %+v", got)
	}

	// 4: local changes survive a ref change.
	setRef(v2[:8])
	write(t, filepath.Join(dir, "file"), "local edit")
	if got := up1(); got.Code != domain.ErrDirty || head() != v1 {
		t.Fatalf("dirty: %+v", got)
	}
	run(t, dir, "checkout", "--", "file")

	// 5: a wrong ref changes nothing.
	setRef("main")
	if got := up1(); got.Code != domain.ErrRefNotFound || head() != v1 {
		t.Fatalf("branch name as ref: %+v", got)
	}

	// Switching by SHA, submodule included.
	setRef(v2[:8])
	if got := up1(); got.Action != app.ActionUpdated || head() != v2 {
		t.Fatalf("switch to SHA: %+v", got)
	}
	if got := status(); got.State != domain.StateClean {
		t.Fatalf("status after switch = %+v", got)
	}

	// A tag on a commit no branch reaches is still found; a moved tag stays put.
	run(t, up, "switch", "-c", "side", v1)
	side := commit(t, up, "side")
	run(t, up, "tag", "side-only")
	run(t, up, "switch", "main")
	run(t, up, "branch", "-D", "side")
	run(t, up, "tag", "-f", "v1.3.0", v2)
	setRef("side-only")
	if got := up1(); got.Action != app.ActionUpdated || head() != side {
		t.Fatalf("tag off every branch: %+v", got)
	}
	setRef("v1.3.0")
	if got := up1(); got.Action != app.ActionUpdated || head() != v1 {
		t.Fatalf("moved tag was followed: %+v", got)
	}

	// Removing ref returns to main and catches up in the same run.
	setRef("")
	if got := up1(); got.Action != app.ActionUpdated {
		t.Fatalf("unpin: %+v", got)
	}
	if b := run(t, dir, "branch", "--show-current"); b != "main" || head() != run(t, up, "rev-parse", "main") {
		t.Fatalf("after unpin: branch %q", b)
	}
	if got := status(); got.State != domain.StateClean {
		t.Fatalf("status after unpin = %+v", got)
	}
}

// `gits add --ref` writes the key in branch's place, raises the version and stays fmt-clean.
func TestAddRef_ManifestStaysCanonical(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, app.ManifestName)
	write(t, path, "# keep\nversion: 1\nrepos:\n  - name: a\n    url: https://host/a.git\n")
	env := &app.Env{Workspace: ws, Store: manifest.New(), FS: fsys.New(), Log: quietLog{t}}

	_, err := app.Add(context.Background(), env, app.Global{}, app.AddOptions{Repo: domain.Repo{
		Name: "b", URL: "https://host/b.git", Ref: "1234567", NoWrite: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	fmtRes, err := app.Format(context.Background(), env, app.Global{DryRun: true})
	if err != nil || fmtRes.Changed() {
		t.Fatalf("fmt wants changes: %+v, %v", fmtRes, err)
	}
	got, _ := os.ReadFile(path)
	for _, want := range []string{"# keep", "version: 2", "ref:"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	m, err := env.LoadManifest()
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := m.Find("b"); b.Ref != "1234567" {
		t.Errorf("ref = %q", b.Ref)
	}
}
